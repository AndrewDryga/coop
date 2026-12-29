//! The keys for daily actions, what Cmd-W closes, and the shortcut guide, which reads every key
//! from the keymap so it cannot drift from the bindings in main.rs.
use super::*;

/// A key as macOS writes it in its menus: ⌃⌥⇧⌘ and the key.
pub fn glyphs(key: &gpui::KeybindingKeystroke) -> String {
    let m = key.modifiers();
    let mut out: String = [(m.control, "⌃"), (m.alt, "⌥"), (m.shift, "⇧"), (m.platform, "⌘")]
        .into_iter()
        .filter_map(|(on, glyph)| on.then_some(glyph))
        .collect();
    out.push_str(&match key.key() {
        "enter" => "↩".to_string(),
        "escape" => "esc".to_string(),
        "tab" => "Tab".to_string(),
        "space" => "Space".to_string(),
        "backspace" => "⌫".to_string(),
        "up" => "↑".to_string(),
        "down" => "↓".to_string(),
        "left" => "←".to_string(),
        "right" => "→".to_string(),
        "-" => "−".to_string(),
        other => other.to_uppercase(),
    });
    out
}

/// The key the keymap shows for an action: the one bound last, as a menu shows it.
pub(crate) fn shown_key(keymap: &gpui::Keymap, action: &dyn gpui::Action) -> Option<String> {
    keymap.bindings_for_action(action).last().and_then(|b| b.keystrokes().first()).map(glyphs)
}

/// What identifies a need between two presses of cmd-shift-n, while the list around it changes.
pub(crate) fn need_key(n: &Need) -> String {
    format!("{}\t{:?}\t{:?}\t{}\t{}", n.project, n.task, n.fork, n.title, n.argv.join(" "))
}

/// The rule of the unread dot: newer than `after`, and not opened. A need with no time is never
/// called new, and with no `after` nothing is.
pub(crate) fn need_unread(after: Option<std::time::SystemTime>, seen: &std::collections::HashSet<String>, n: &Need) -> bool {
    after.is_some_and(|after| n.since.is_some_and(|since| since > after)) && !seen.contains(&need_key(n))
}

impl Shell {
    /// Cmd-W: closes the one thing on top, then the open tab below the page. False when nothing
    /// is open, and the window closes.
    pub fn close_open(&mut self, cx: &mut Context<Self>) -> bool {
        // A second Cmd-W that confirms stopping a busy agent comes before anything else.
        if let Some(project) = self.agent_open.clone()
            && self.armed_action() == Some(&format!("close-agent\t{project}"))
        {
            self.delete_armed = None;
            self.close_agent_tab(&project, cx);
            return true;
        }
        if self.close_top(cx) {
            return true;
        }
        if let Some(project) = self.agent_open.clone() {
            match self.project_threads.get(&project) {
                // A busy agent is stopped only by a second press, as other work that is running.
                Some(t) if t.busy() => {
                    self.arm(format!("close-agent\t{project}"), cx);
                    self.say("The Super Agent is answering. Press ⌘W again within 6 seconds to stop it and close its tab.", cx);
                }
                // As the tab's close button: the conversation is kept, its agent stops.
                Some(t) if !t.is_empty() => self.close_agent_tab(&project, cx),
                _ => self.switch_agent(None, cx),
            }
            cx.notify();
            return true;
        }
        if let Some(console) = self.console.clone() {
            let ended = console.text.lock().unwrap_or_else(|e| e.into_inner()).exit.is_some();
            // A finished command, or a tab that follows a log, leaves for good. A command that runs
            // goes on without its tab. A sign-in only folds: closing its tab would cancel it.
            if ended || console.follows {
                self.remove_console(&console);
            } else if console.signs_in() {
                self.console = None;
            } else {
                self.hide_console(&console);
            }
            cx.notify();
            return true;
        }
        false
    }

    /// What the Super Agent tab's close button does.
    fn close_agent_tab(&mut self, project: &str, cx: &mut Context<Self>) {
        if let Some(t) = self.project_threads.remove(project) {
            t.close();
        }
        if self.agent_open.as_deref() == Some(project) {
            self.switch_agent(None, cx);
        }
        cx.notify();
    }

    /// Cmd-N: the Tasks page's New task form.
    pub fn new_task(&mut self, window: &mut Window, cx: &mut Context<Self>) {
        if self.is_bare() || self.lightbox.is_some() {
            return;
        }
        self.sheet = None;
        self.go(Page::Tasks, cx);
        self.start_task(window, cx);
    }

    /// Cmd-Return: sends the typed answer from the answer field, or approves the open request while no
    /// other field has the keyboard.
    /// Only a request's first question: a question that appears after a yes, such as whether to
    /// trust a server's keys, is answered with its button, so a quick second press says nothing to it.
    pub fn send_or_approve(&mut self, window: &mut Window, cx: &mut Context<Self>) {
        // Every press is recorded, so the repeat of a held key is known wherever the first went.
        let fresh = self.fresh_press("enter");
        // Build consent belongs to its own button. Nothing behind the review may answer.
        if self.build_review.is_some() || self.sheet.is_some() || self.lightbox.is_some() {
            return;
        }
        if self.answer_input.read(cx).focus_handle(cx).is_focused(window) {
            return self.send_answer(cx);
        }
        // An approval widens what agents may reach, so a key press must never give one by
        // accident: while another field has the keyboard, such as a search or the drawer's message
        // box, the request waits for its button. That includes the port fields of the blocked and
        // approval panels.
        // The secret form's field is not a text input, and its Save has its own key.
        if crate::input::typing(window) || self.secret_form.is_some() {
            self.field_at = crate::model::now();
            return;
        }
        // Nor by a held key repeating, nor on a request that only just appeared, nor within a
        // second of a field having the keyboard: that press was meant as "send".
        let at = crate::model::now();
        if !fresh || at - self.request_seen.1 < crate::ui::GUARD_REST || at - self.field_at < 1. {
            return;
        }
        let first = |r: &crate::approve::Review| r.question.is_some() && r.answered.is_empty() && r.done.is_none();
        if self.page == Page::Network
            && self.approval.is_some()
            && self.approve.as_ref().is_some_and(|s| {
                let r = s.review();
                first(&r) && r.settings_preview().is_none()
            })
        {
            return self.answer_approval(true, cx);
        }
        if self.page == Page::Boxes && self.start_review.as_ref().is_some_and(|s| first(&s.review())) {
            self.answer_services(true, cx);
        }
    }

    /// Cmd-Shift-N: opens the next need in the Needs you page's order, after the one opened last.
    /// Only needs that open a place in the app take part: a build, a sign-in or a folder in Finder
    /// waits for its button. With none, the Needs you page opens.
    pub fn next_need(&mut self, cx: &mut Context<Self>) {
        if self.is_bare() || self.lightbox.is_some() {
            return;
        }
        let needs = self.need_places();
        self.sheet = None;
        let after = self.need_cursor.as_ref().and_then(|key| needs.iter().position(|(n, _)| need_key(n) == *key));
        let Some((n, route)) = needs.get(after.map_or(0, |i| (i + 1) % needs.len())).cloned() else {
            self.need_cursor = None;
            return self.go(Page::Needs, cx);
        };
        self.need_cursor = Some(need_key(&n));
        self.open_need_place(&n, route, cx);
    }

    /// Return on the Needs you page: opens the need Up and Down chose, if it opens a place.
    pub fn open_chosen_need(&mut self, cx: &mut Context<Self>) {
        let chosen = self.need_places().into_iter().find(|(n, _)| self.need_cursor.as_ref() == Some(&need_key(n)));
        if let Some((n, route)) = chosen {
            self.open_need_place(&n, route, cx);
        }
    }

    /// The needs in the Needs you page's order that open a place in the app: a build, a sign-in
    /// or a folder in Finder waits for its button.
    fn need_places(&self) -> Vec<(Need, NeedRoute)> {
        let shared = self.shared().clone();
        let w = shared.world.lock().unwrap_or_else(|e| e.into_inner());
        views::needs::in_order(&w, &self.scope)
            .into_iter()
            .map(|n| {
                let running = n.kind == NeedKind::Build && w.project(&n.project).and_then(|p| self.box_console(p)).is_some();
                (n.clone(), need_route(n, running))
            })
            .filter(|(_, route)| !matches!(route, NeedRoute::Folder | NeedRoute::Build | NeedRoute::SignIn(_) | NeedRoute::Storage))
            .collect()
    }

    /// A need is unread when it came after `unread_after` and the person has not opened it.
    pub fn need_unread(&self, n: &Need) -> bool {
        need_unread(self.unread_after, &self.needs_seen, n)
    }

    fn open_need_place(&mut self, n: &Need, route: NeedRoute, cx: &mut Context<Self>) {
        self.needs_seen.insert(need_key(n));
        let project = n.project.as_str();
        // The routes of `need_row` that only open a place.
        match route {
            NeedRoute::Conversation(id) => {
                self.open_task(project, &id, cx);
                self.thread_follow.set(true);
            }
            NeedRoute::ForkConversation(name) => {
                self.open_fork(project, &name, cx);
                self.tab = Tab::Activity;
            }
            NeedRoute::Task(id) => self.open_task(project, &id, cx),
            NeedRoute::Fork(name) => self.open_fork(project, &name, cx),
            NeedRoute::Branch => self.open_branch(project, cx),
            NeedRoute::ShowBuild => {
                let console = {
                    let shared = self.shared().clone();
                    let w = shared.world.lock().unwrap_or_else(|e| e.into_inner());
                    w.project(project).and_then(|p| self.box_console(p))
                };
                if let Some(console) = console {
                    self.show_console(console, cx);
                }
            }
            NeedRoute::Approval => self.open_approval(project, cx),
            NeedRoute::Secret(name) => self.open_secret(project, &name, cx),
            NeedRoute::Page(page) => self.go(page, cx),
            NeedRoute::Folder | NeedRoute::Build | NeedRoute::SignIn(_) | NeedRoute::Storage => {}
        }
        cx.notify();
    }

    /// Cmd-R: reads the projects in view again now, rather than at the next file change.
    pub fn refresh(&mut self, cx: &mut Context<Self>) {
        if self.is_bare() {
            return;
        }
        let paths: Vec<String> = {
            let w = self.shared().world.lock().unwrap_or_else(|e| e.into_inner());
            views::tasks::reread_paths(&w, &self.scope)
        };
        if self.mode == Mode::Live {
            for path in &paths {
                live::reread(path);
            }
        }
        self.refresh_open_docs(cx);
        let what = match paths.len() {
            1 => "the project".to_string(),
            n => format!("{n} projects"),
        };
        self.say(format!("Reading {what} again"), cx);
    }

    /// Cmd-F: puts the cursor in the page's search field, on a page that has one.
    pub fn find(&mut self, window: &mut Window, cx: &mut Context<Self>) {
        if self.sheet.is_some() || self.lightbox.is_some() || self.is_bare() {
            return;
        }
        let field = match self.page {
            Page::Boxes if self.diagnostics.open => self.diagnostics.search.clone(),
            Page::Network if self.activity.open => self.activity.search.clone(),
            Page::Tasks => self.task_search.clone(),
            // An open checkout's own file filter is the search the person is looking at.
            Page::Review if self.standalone_checkout().or(self.fork_edits()).is_some() => {
                self.wide_diff = false;
                match self.standalone_checkout().or(self.fork_edits()) {
                    Some(open) => open.filter().clone(),
                    None => return,
                }
            }
            Page::Review => {
                // The search is at the top of the list: a hidden list shows again.
                self.wide_diff = false;
                self.review_search.clone()
            }
            _ => return,
        };
        self.run_menu = None;
        let focus = field.read(cx).focus_handle(cx);
        window.focus(&focus, cx);
        cx.notify();
    }

    /// The shortcut guide: each line's words from `crate::guide`, its keys from the keymap.
    pub(super) fn shortcuts_card(&self, cx: &mut Context<Self>) -> Div {
        let keymap = cx.key_bindings();
        let keymap = keymap.borrow();
        let group = |(name, rows): (&'static str, Vec<crate::GuideRow>)| {
            let rows: Vec<(&'static str, Vec<String>)> = rows
                .into_iter()
                .map(|(label, actions)| (label, actions.iter().filter_map(|a| shown_key(&keymap, a.as_ref())).collect::<Vec<_>>()))
                .filter(|(_, keys)| !keys.is_empty())
                .collect();
            div()
                .flex()
                .flex_col()
                .gap(px(6.))
                .child(div().pb(px(2.)).type_md().font_weight(FontWeight::SEMIBOLD).text_color(theme::text()).child(name))
                .children(rows.into_iter().map(|(label, keys)| {
                    div()
                        .flex()
                        .items_center()
                        .gap(px(12.))
                        .min_h(px(20.))
                        .child(div().flex_1().min_w_0().type_base().text_color(theme::body()).clipped(label))
                        .child(div().flex().flex_none().gap(px(4.)).children(keys.into_iter().map(|k| keycap(k, theme::muted()))))
                }))
        };
        // The first group is the key table's: the keys that work in every part of the window.
        let everywhere = div()
            .flex()
            .flex_col()
            .gap(px(6.))
            .child(div().pb(px(2.)).type_md().font_weight(FontWeight::SEMIBOLD).text_color(theme::text()).child("Moving around"))
            .children(crate::keys::EVERYWHERE.iter().map(|row| {
                div()
                    .flex()
                    .items_center()
                    .gap(px(12.))
                    .min_h(px(20.))
                    .child(div().flex_1().min_w_0().type_base().text_color(theme::body()).clipped(row.words))
                    .child(div().flex().flex_none().gap(px(4.)).children(row.keys.split_whitespace().map(|k| keycap(k, theme::muted()))))
            }));
        let mut groups = crate::guide().into_iter();
        // Two columns of about the same height, which fit a 900-point window.
        let left: Vec<_> = std::iter::once(everywhere).chain(groups.by_ref().take(2).map(group)).collect();
        let right: Vec<_> = groups.map(group).collect();
        let column = |groups: Vec<Div>| div().flex_1().min_w_0().flex().flex_col().gap(px(20.)).children(groups);
        sheet(760.)
            .flex()
            .flex_col()
            .gap(px(20.))
            .child(
                div()
                    .flex()
                    .items_center()
                    .justify_between()
                    .child(title_xl().child("Keyboard shortcuts"))
                    .child(icon_button("shortcuts-close", Glyph::Close, "Closes the shortcut guide").on_click(cx.listener(|this, _, _, cx| this.dismiss(cx)))),
            )
            .child(div().flex().gap(px(32.)).child(column(left)).child(column(right)))
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn keys_read_as_the_mac_menus_write_them() {
        let key = |s: &'static str| glyphs(&gpui::KeybindingKeystroke::from_keystroke(gpui::Keystroke::parse(s).unwrap()));
        assert_eq!(key("cmd-shift-n"), "⇧⌘N");
        assert_eq!(key("cmd-enter"), "⌘↩");
        assert_eq!(key("cmd--"), "⌘−");
        assert_eq!(key("escape"), "esc");
        assert_eq!(key("ctrl-alt-up"), "⌃⌥↑");
        assert_eq!(key("cmd-/"), "⌘/");
    }
}
