use super::*;
use gpui::{AnyElement, MouseDownEvent};

pub(super) const MENU: &str = "checkout-file-menu";

pub(super) fn single_hunk(targets: &Selection) -> bool {
    targets.len() == 1 && matches!(targets.values().next(), Some(Pick::Hunks { ids, .. }) if ids.len() == 1)
}

/// A file's staging box. One that cannot be pressed now has no fill and the disabled ink.
pub(super) fn check(on: bool, partial: bool, enabled: bool) -> Div {
    let (edge, ink) = match (on, enabled) {
        (_, false) => (theme::ring(), theme::text_disabled()),
        (true, true) => (theme::cyan(), theme::on_accent()),
        (false, true) => (theme::white(0.25), theme::on_accent()),
    };
    div()
        .size(px(14.))
        .flex_none()
        .rounded(px(4.))
        .border_1()
        .border_color(edge)
        .flex()
        .items_center()
        .justify_center()
        .when(on, |d| {
            d.when(enabled, |d| d.bg(theme::cyan()))
                .when(partial, |d| d.child(div().w(px(8.)).h(px(2.)).bg(ink)))
                .when(!partial, |d| d.child(icon("check", 12., ink)))
        })
}

/// Why a file's staging box takes no press now.
pub(super) fn stage_why(selectable: bool, loading: bool) -> &'static str {
    if !selectable {
        "Read only: this file cannot be staged from here"
    } else if loading {
        "Wait for the changes to load"
    } else {
        "Wait for Git to finish"
    }
}

// File navigation and the context menu share a highlight. Only explicit
// staging actions change the candidate commit.
#[derive(Default)]
pub(super) struct Highlights {
    pub files: BTreeSet<usize>,
    pub(super) anchor: Option<usize>,
}

impl Highlights {
    fn click(&mut self, i: usize, toggle: bool, shift: bool, visible: &[usize]) {
        if !toggle {
            self.files.clear();
        }
        if shift && let Some(a) = self.anchor.filter(|a| visible.binary_search(a).is_ok()) {
            self.files.extend(visible.iter().copied().filter(|n| (a.min(i)..=a.max(i)).contains(n)));
        } else {
            if !toggle || !self.files.remove(&i) {
                self.files.insert(i);
            }
            self.anchor = Some(i);
        }
    }

    fn target(&mut self, i: usize) {
        if !self.files.contains(&i) {
            self.click(i, false, false, &[]);
        }
    }

    pub fn filter(&mut self, visible: &[usize]) {
        self.files.retain(|i| visible.binary_search(i).is_ok());
        self.anchor = self.anchor.filter(|i| visible.binary_search(i).is_ok());
    }
}

impl Review {
    pub(super) fn highlighted_files(&self) -> Selection {
        self.highlights.files.iter().map(|&i| (i, Pick::File)).collect()
    }
}

impl Shell {
    pub(super) fn stage_file(&mut self, ticket: &Arc<Snapshot>, i: usize, cx: &mut Context<Self>) {
        let Some(r) = self.checkout.as_mut().filter(|r| Arc::ptr_eq(&r.snapshot, ticket)) else { return };
        if self.checkout_writing || r.loading || !r.snapshot.files[i].selectable() {
            return;
        }
        if r.feed.fully_staged(i, r.checked.get(&i)) {
            r.checked.remove(&i);
        } else {
            r.checked.insert(i, Pick::File);
        }
        r.selection_changed(cx);
        cx.notify();
    }

    pub(super) fn checkout_click(&mut self, ticket: &Arc<Snapshot>, i: usize, toggle: bool, shift: bool, cx: &mut Context<Self>) {
        if self.checkout_writing {
            return;
        }
        let Some(r) = self.checkout.as_mut().filter(|r| Arc::ptr_eq(&r.snapshot, ticket)) else { return };
        if !r.loading {
            let visible =
                if shift { r.feed.files().iter().copied().filter(|&n| r.snapshot.files[n].selectable()).collect() } else { Vec::new() };
            if r.snapshot.files[i].selectable() {
                r.highlights.click(i, toggle, shift, &visible);
            } else if !toggle && !shift {
                r.highlights = Highlights::default();
            }
        }
        if !shift && !toggle {
            r.history = None;
            r.feed.show_file(i);
        }
        cx.notify();
    }

    pub(super) fn checkout_context(&mut self, ticket: &Arc<Snapshot>, i: usize, ev: &MouseDownEvent, cx: &mut Context<Self>) {
        if self.checkout_writing {
            return;
        }
        // GPUI turns a macOS Control-click into a right click, clearing
        // the event's control bit. AppKit still has the physical modifiers.
        #[cfg(target_os = "macos")]
        let control = {
            let flags: usize = unsafe { objc2::msg_send![objc2::class!(NSEvent), modifierFlags] };
            flags & (1 << 18) != 0
        };
        #[cfg(not(target_os = "macos"))]
        let control = ev.modifiers.control;
        cx.stop_propagation();
        if control {
            self.checkout_click(ticket, i, true, ev.modifiers.shift, cx);
            return;
        }
        self.checkout_menu(ticket, i, ev.position, cx);
    }

    /// The file menu of a right click, also opened by a row's More button from the keyboard.
    pub(super) fn checkout_menu(&mut self, ticket: &Arc<Snapshot>, i: usize, at: gpui::Point<gpui::Pixels>, cx: &mut Context<Self>) {
        if self.checkout_writing {
            return;
        }
        let Some(r) = self.checkout.as_mut().filter(|r| Arc::ptr_eq(&r.snapshot, ticket) && !r.loading) else { return };
        r.highlights.target(i);
        r.menu = Some((at, false));
        self.run_menu = Some(MENU);
        cx.notify();
    }
}

fn discard_question(count: usize, new: usize) -> String {
    match (count, new) {
        (1, 0) => "Discard changes?".into(),
        (1, _) => "Delete new file?".into(),
        (_, 0) => format!("Discard changes to {count} files?"),
        _ if new == count => format!("Delete {count} new files?"),
        _ => {
            let files = if new == 1 { "file" } else { "files" };
            let rest = count - new;
            let others = if rest == 1 { "other" } else { "others" };
            format!("Delete {new} new {files} and restore {rest} {others}?")
        }
    }
}

pub(super) fn menu(r: &Review, busy: bool, cx: &mut Context<Shell>) -> Option<AnyElement> {
    let (position, confirm) = r.menu?;
    let targets = r.highlighted_files();
    let (&first, _) = targets.first_key_value()?;
    let count = targets.len();
    let ticket = r.snapshot.clone();
    let mut card = super::super::tasks::menu_card(MENU, if confirm { 272. } else { 230. }, cx);
    if confirm {
        let new = targets.keys().filter(|&&i| ticket.files[i].is_new()).count();
        let title = discard_question(count, new);
        let body = div()
            .p(px(10.))
            .flex()
            .flex_col()
            .gap(px(5.))
            .text_size(px(12.))
            .text_color(theme::muted())
            .child(div().text_size(px(13.)).font_weight(FontWeight::SEMIBOLD).text_color(theme::text()).child(title))
            .when(count == 1, |d| d.child(div().min_w_0().clipped_path(ticket.files[first].path.clone())));
        card = card.child(
            body.child(
                div()
                    .mt(px(7.))
                    .flex()
                    .items_center()
                    .justify_end()
                    .gap(px(8.))
                    .child(button("cancel-files", "Cancel", false).on_click(cx.listener(|shell, _, _, cx| shell.shut_run_menu(cx))))
                    .child(if busy {
                        idle_button("discard-files", "Discard", "Wait for Git to finish.")
                    } else {
                        danger_button("discard-files", "Discard").on_click(cx.listener(move |shell, _, _, cx| {
                            if shell.checkout.as_ref().is_some_and(|r| {
                                Arc::ptr_eq(&r.snapshot, &ticket) && r.highlighted_files() == targets && r.menu == Some((position, true))
                            }) {
                                shell.shut_run_menu(cx);
                                shell.write_checkout(Edit::DiscardFiles(targets.clone()), cx);
                            }
                        }))
                    }),
            ),
        );
    } else {
        let all = targets.keys().all(|i| r.feed.fully_staged(*i, r.checked.get(i)));
        let verb = if all { "Unstage" } else { "Stage" };
        let what = if count == 1 { "File".to_owned() } else { format!("{count} Files") };
        let discard = if count == 1 && ticket.files[first].is_new() {
            "Discard New File…".to_owned()
        } else if count == 1 {
            "Discard Changes…".to_owned()
        } else {
            format!("Discard Changes to {what}…")
        };
        let check = ticket.clone();
        let selected = targets.clone();
        card = card
            .child(menu_row("stage-files", None, format!("{verb} {what}"), None, false).on_click(cx.listener(move |shell, _, _, cx| {
                shell.shut_run_menu(cx);
                if let Some(r) = shell.checkout.as_mut().filter(|r| {
                    !shell.checkout_writing && !r.loading && Arc::ptr_eq(&r.snapshot, &check) && r.highlighted_files() == selected
                }) {
                    if all {
                        r.checked.retain(|i, _| !selected.contains_key(i));
                    } else {
                        r.checked.extend(selected.clone());
                    }
                    r.selection_changed(cx);
                    cx.notify();
                }
            })))
            .child(menu_row("discard-file", None, discard, None, false).text_color(theme::danger()).on_click(cx.listener(
                move |shell, _, _, cx| {
                    if let Some(r) =
                        shell.checkout.as_mut().filter(|r| Arc::ptr_eq(&r.snapshot, &ticket) && r.highlighted_files() == targets)
                    {
                        r.menu = Some((position, true));
                        cx.notify();
                    }
                },
            )));
    }
    Some(gpui::deferred(gpui::anchored().position(position).snap_to_window().child(card.relative())).with_priority(2).into_any_element())
}

fn toggle(selection: &mut Selection, i: usize, digest: [u8; 32], n: usize, count: usize) {
    let mut ids = match selection.remove(&i) {
        Some(Pick::File) => (0..count).collect(),
        Some(Pick::Hunks { ids, digest: d }) if digest == d => ids,
        _ => BTreeSet::new(),
    };
    if !ids.remove(&n) {
        ids.insert(n);
    }
    if !ids.is_empty() {
        selection.insert(i, Pick::Hunks { digest, ids });
    }
}

pub(super) fn hunk(
    shell: &Shell,
    i: usize,
    preview: &Arc<feed::Preview>,
    n: usize,
    staged: bool,
    cx: &mut Context<Shell>,
) -> Option<AnyElement> {
    let r = shell.checkout.as_ref()?;
    let digest = preview.digest?;
    let enabled = !r.loading && !shell.checkout_writing;
    let ticket = preview.clone();
    let target = preview.clone();
    let count = preview.hunks.len();
    let range = &preview.hunks[n].range;
    // Leave two points inside the toolbar on each side of the hover fill.
    let tool = |id: &'static str, active| {
        action_if(id, active).flex().items_center().justify_center().h(px(super::super::review::ROW - 5.)).rounded(px(4.))
    };
    let jump = |back: bool, cx: &mut Context<Shell>| {
        let to = r.feed.neighbor(i, n, back);
        let from = preview.clone();
        let name = if back { "up" } else { "down" };
        let (label, why) = if back { ("Previous hunk", "This is the first hunk") } else { ("Next hunk", "This is the last hunk") };
        // Inline: the toolbar is one diff row high.
        IconSize::INLINE.button_if(name, name, label, to.is_some(), why).when_some(to, |d, to| {
            d.on_click(cx.listener(move |this, _, _, cx| {
                if let Some(r) = this.checkout.as_mut().filter(|r| r.feed.valid(i, &from)) {
                    r.feed.jump(to);
                    cx.notify();
                }
            }))
        })
    };
    let select = tool(if staged { "unstage-hunk" } else { "select-hunk" }, enabled)
        .w(px(68.))
        .gap(px(4.))
        .when(staged, |d| d.text_color(theme::cyan()).child(icon("check", 12., theme::cyan())))
        .child(if staged { "Staged" } else { "Stage" })
        .map(|d| {
            if enabled {
                d.tooltip(tip(format!(
                    "{}\n{range}",
                    if staged { "Unstage this hunk from the Coop commit" } else { "Stage this hunk for the Coop commit" }
                )))
            } else {
                disabled(d, stage_why(true, r.loading))
            }
        })
        .when(enabled, |d| {
            d.hover(|s| s.bg(theme::white(0.08))).on_click(cx.listener(move |this, _, _, cx| {
                if !this.checkout_writing
                    && let Some(r) = this.checkout.as_mut().filter(|r| !r.loading && r.feed.valid(i, &ticket))
                {
                    toggle(&mut r.checked, i, digest, n, count);
                    r.selection_changed(cx);
                    cx.notify();
                }
            }))
        });
    let controls = div()
        // Toolbar gestures must never begin or finish a line comment.
        .on_mouse_down(gpui::MouseButton::Left, |_, _, cx| cx.stop_propagation())
        .on_mouse_up(gpui::MouseButton::Left, |_, _, cx| cx.stop_propagation())
        .flex_none()
        .flex()
        .h(px(super::super::review::ROW))
        .items_center()
        .ml(px(8.))
        .mr(px(14.))
        .px(px(2.))
        .rounded_b(px(7.))
        .bg(theme::raised())
        .border_x_1()
        .border_b_1()
        .border_color(theme::white(0.10))
        .shadow_sm()
        .font_family(theme::SANS)
        .text_size(px(12.))
        .line_height(px(16.))
        .font_weight(FontWeight::MEDIUM)
        .text_color(theme::text())
        .child(select)
        .when(enabled, |d| {
            d.child(
                tool("discard-hunk", true)
                    .px(px(7.))
                    .hover(|s| s.bg(theme::alpha(theme::danger(), 0.12)).text_color(theme::danger()))
                    .child("Discard")
                    .tooltip(tip("Discards this hunk. Discarded changes keeps it to bring back."))
                    .on_click(cx.listener(move |this, _, _, cx| {
                        if this.checkout.as_ref().is_some_and(|r| r.feed.valid(i, &target)) {
                            this.write_checkout(Edit::Discard(Selection::from([(i, Pick::Hunks { digest, ids: [n].into() })])), cx);
                        }
                    })),
            )
        })
        .child(div().w(px(1.)).h(px(12.)).mx(px(3.)).bg(theme::white(0.12)))
        .child(jump(false, cx))
        .child(jump(true, cx));
    Some(controls.into_any_element())
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn discard_questions_summarize_the_whole_selection() {
        assert_eq!(discard_question(1, 0), "Discard changes?");
        assert_eq!(discard_question(1, 1), "Delete new file?");
        assert_eq!(discard_question(2, 2), "Delete 2 new files?");
        assert_eq!(discard_question(2, 1), "Delete 1 new file and restore 1 other?");
        assert_eq!(discard_question(100, 0), "Discard changes to 100 files?");
        assert_eq!(discard_question(100, 2), "Delete 2 new files and restore 98 others?");
        assert_eq!(discard_question(100, 100), "Delete 100 new files?");
    }

    #[test]
    fn highlights_preserve_menu_groups_and_exclude_hidden_rows() {
        let visible = [1, 2, 4, 5, 8];
        let mut h = Highlights::default();
        h.click(5, false, false, &visible);
        h.click(2, false, true, &visible);
        assert_eq!(h.files, [2, 4, 5].into());
        h.click(4, true, false, &visible);
        assert_eq!(h.files, [2, 5].into());
        h.click(8, true, true, &visible);
        assert_eq!(h.files, [2, 4, 5, 8].into());
        h.filter(&[2, 5]);
        h.target(2);
        assert_eq!(h.files, [2, 5].into());
        assert_eq!(h.anchor, None);
        h.target(1);
        assert_eq!(h.files, [1].into());
        h.click(8, true, false, &visible);
        assert_eq!(h.files, [1, 8].into());
    }

    #[test]
    fn only_one_hunk_can_skip_confirmation() {
        let mut s = Selection::new();
        assert!(!single_hunk(&s));
        s.insert(1, Pick::File);
        assert!(!single_hunk(&s));
        s.insert(1, Pick::Hunks { digest: [1; 32], ids: [0, 1].into() });
        assert!(!single_hunk(&s));
        toggle(&mut s, 1, [1; 32], 1, 2);
        assert!(single_hunk(&s));
        s.insert(2, Pick::File);
        assert!(!single_hunk(&s));
    }

    #[test]
    fn checkout_hunk_unchecking_from_whole_preserves_other_blocks() {
        let mut s = Selection::from([(4, Pick::File), (5, Pick::File)]);
        toggle(&mut s, 4, [1; 32], 1, 3);
        assert_eq!(s[&4], Pick::Hunks { digest: [1; 32], ids: [0, 2].into() });
        toggle(&mut s, 4, [1; 32], 2, 3);
        toggle(&mut s, 4, [1; 32], 0, 3);
        assert_eq!(s, Selection::from([(5, Pick::File)]));
    }
}
