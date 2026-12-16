use super::*;
use crate::model::RowKind;
use gpui::{AnyElement, MouseDownEvent};

pub(super) const MENU: &str = "checkout-file-menu";

pub(super) fn single_hunk(targets: &Selection) -> bool {
    targets.len() == 1 && matches!(targets.values().next(), Some(Pick::Hunks { ids, .. }) if ids.len() == 1)
}

pub(super) fn check(on: bool, partial: bool) -> Div {
    div()
        .size(px(14.))
        .flex_none()
        .rounded(px(4.))
        .border_1()
        .border_color(if on { theme::amber() } else { theme::white(0.25) })
        .flex()
        .items_center()
        .justify_center()
        .when(on, |d| {
            d.bg(theme::amber())
                .when(partial, |d| d.child(div().w(px(8.)).h(px(2.)).bg(theme::on_accent())))
                .when(!partial, |d| d.child(icon("check", 12., theme::on_accent())))
        })
}

impl Review {
    fn select_file(&mut self, i: usize, shift: bool, cx: &gpui::App) {
        if !self.snapshot.files[i].selectable() || self.pending.is_some() {
            return;
        }
        if shift && let Some(start) = self.anchor.or(self.current) {
            let q = self.filter.read(cx).text().trim().to_lowercase();
            for n in start.min(i)..=start.max(i) {
                if self.matches(n, &q) && self.snapshot.files[n].selectable() {
                    self.checked.entry(n).or_insert(Pick::File);
                }
            }
            self.anchor = Some(start);
        } else {
            if self.checked.get(&i) == Some(&Pick::File) {
                self.checked.remove(&i);
            } else {
                self.checked.insert(i, Pick::File);
            }
            self.anchor = Some(i);
        }
        self.error = None;
    }
}

impl Shell {
    pub(super) fn checkout_click(&mut self, ticket: &Arc<Snapshot>, i: usize, toggle: bool, shift: bool, cx: &mut Context<Self>) {
        if self.checkout_writing {
            return;
        }
        let Some(r) = self.checkout.as_mut().filter(|r| Arc::ptr_eq(&r.snapshot, ticket)) else { return };
        if (toggle || shift) && r.pending.is_none() && r.snapshot.files[i].selectable() {
            let previous = r.checked.len();
            let range = shift && r.anchor.or(r.current).is_some();
            r.select_file(i, shift, cx);
            if !range || previous != r.checked.len() {
                r.selection_changed(cx)
            }
        } else if r.pending.is_none() {
            r.anchor = Some(i);
            r.current = Some(i);
            r.feed.expand(i);
            self.follow_checkout_filter(false, cx);
        } else {
            r.feed.show_file(i);
        }
        cx.notify();
    }

    pub(super) fn request_checkout_discard(&mut self, targets: Selection, cx: &mut Context<Self>) {
        if self.checkout_writing {
            return;
        }
        let Some(r) = self.checkout.as_mut().filter(|r| !r.loading && r.pending.is_none()) else { return };
        if single_hunk(&targets) {
            self.write_checkout(Edit::Discard(targets), cx);
            return;
        }
        let Some((&i, first)) = targets.first_key_value() else { return };
        let hunk = match first {
            Pick::Hunks { ids, .. } => ids.first().copied(),
            Pick::File => None,
        };
        r.pending = Some(targets);
        r.menu = None;
        r.error = None;
        self.follow_checkout_filter(false, cx);
        if let Some(r) = &mut self.checkout {
            r.feed.show_file(i);
            if let Some(n) = hunk {
                r.feed.jump((i, n));
            }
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
        if control {
            self.checkout_click(ticket, i, true, ev.modifiers.shift, cx);
            return;
        }
        let Some(r) = self.checkout.as_mut().filter(|r| Arc::ptr_eq(&r.snapshot, ticket) && r.pending.is_none()) else { return };
        r.menu = Some((i, ev.position));
        self.run_menu = Some(MENU);
        cx.stop_propagation();
        cx.notify();
    }
}

pub(super) fn menu(r: &Review, cx: &mut Context<Shell>) -> Option<AnyElement> {
    let (i, position) = r.menu?;
    let ticket = r.snapshot.clone();
    let mut card = super::super::tasks::menu_card(MENU, 210., cx).child(
        menu_row("discard-file", None, "Discard file changes…".into(), None, false).text_color(theme::danger()).on_click(cx.listener(
            move |this, _, _, cx| {
                this.shut_run_menu(cx);
                if this.checkout.as_ref().is_some_and(|r| Arc::ptr_eq(&r.snapshot, &ticket)) {
                    this.request_checkout_discard(Selection::from([(i, Pick::File)]), cx);
                }
            },
        )),
    );
    if r.checked.contains_key(&i) && r.checked.len() > 1 {
        let ticket = r.snapshot.clone();
        let selected = r.checked.clone();
        card = card.child(
            menu_row("discard-checked", None, format!("Discard selection ({})…", selected.len()), None, false)
                .text_color(theme::danger())
                .on_click(cx.listener(move |this, _, _, cx| {
                    this.shut_run_menu(cx);
                    if this.checkout.as_ref().is_some_and(|r| Arc::ptr_eq(&r.snapshot, &ticket) && r.checked == selected) {
                        this.request_checkout_discard(selected.clone(), cx);
                    }
                })),
        );
    }
    Some(gpui::deferred(gpui::anchored().position(position).snap_to_window().child(card.relative())).with_priority(2).into_any_element())
}

pub(super) fn hunk_rows(diff: &Diff) -> Vec<usize> {
    diff.rows.iter().enumerate().filter_map(|(n, row)| matches!(row.kind, RowKind::Hunk).then_some(n)).collect()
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

pub(super) fn hunk(shell: &Shell, i: usize, preview: &Arc<feed::Preview>, n: usize, cx: &mut Context<Shell>) -> Option<AnyElement> {
    let r = shell.checkout.as_ref()?;
    let digest = preview.digest?;
    let selected = match r.selection().get(&i) {
        Some(Pick::File) => true,
        Some(Pick::Hunks { ids, digest: d }) => *d == digest && ids.contains(&n),
        None => false,
    };
    let enabled = r.pending.is_none() && !r.loading && !shell.checkout_writing;
    let ticket = preview.clone();
    let target = preview.clone();
    let count = preview.headers.len();
    let label = preview.diff.rows[preview.headers[n]].text.clone();
    let jump = |back: bool, cx: &mut Context<Shell>| {
        let to = r.feed.neighbor(i, n, back);
        let from = preview.clone();
        let name = if back { "up" } else { "down" };
        action_if(name, to.is_some())
            .size(px(22.))
            .flex()
            .items_center()
            .justify_center()
            .rounded(px(5.))
            .child(icon(name, 13., if to.is_some() { theme::body() } else { theme::white(0.2) }))
            .tooltip(tip(if back { "Previous hunk" } else { "Next hunk" }))
            .when_some(to, |d, to| {
                d.hover(|s| s.bg(theme::white(0.08))).on_click(cx.listener(move |this, _, _, cx| {
                    if let Some(r) = this.checkout.as_mut().filter(|r| r.feed.valid(i, &from)) {
                        r.feed.jump(to);
                        cx.notify();
                    }
                }))
            })
    };
    let controls = div()
        .flex_none()
        .flex()
        .items_center()
        .gap(px(1.))
        .p(px(2.))
        .rounded(px(7.))
        .bg(theme::surface())
        .border_1()
        .border_color(theme::white(0.09))
        .text_size(px(12.))
        .font_weight(FontWeight::MEDIUM)
        .when(enabled, |d| {
            d.child(
                action("discard-hunk")
                    .flex()
                    .items_center()
                    .h(px(22.))
                    .px(px(7.))
                    .rounded(px(5.))
                    .text_color(theme::body())
                    .hover(|s| s.bg(theme::alpha(theme::danger(), 0.12)).text_color(theme::danger()))
                    .child("Discard")
                    .tooltip(tip("Discard this hunk immediately. Undo is available in the header."))
                    .on_click(cx.listener(move |this, _, _, cx| {
                        if this.checkout.as_ref().is_some_and(|r| r.feed.valid(i, &target)) {
                            this.request_checkout_discard(Selection::from([(i, Pick::Hunks { digest, ids: [n].into() })]), cx);
                        }
                    })),
            )
            .child(div().w(px(1.)).h(px(13.)).mx(px(2.)).bg(theme::rule()))
        })
        .child(jump(false, cx))
        .child(jump(true, cx));
    Some(
        div()
            .h(px(34.))
            .w_full()
            .flex()
            .items_center()
            .gap(px(10.))
            .pr(px(10.))
            .bg(theme::alpha(theme::cyan(), if selected { 0.12 } else { 0.05 }))
            .child(
                action_if("select-hunk", enabled)
                    .flex()
                    .flex_1()
                    .min_w_0()
                    .h_full()
                    .items_center()
                    .gap(px(10.))
                    .pl(px(13.))
                    .child(check(selected, false))
                    .child(
                        div()
                            .min_w_0()
                            .font_family(MONO)
                            .text_size(px(12.))
                            .text_color(if selected { theme::cyan() } else { theme::muted() })
                            .clipped(label),
                    )
                    .when(enabled, |d| {
                        d.hover(|s| s.bg(theme::white(0.035))).on_click(cx.listener(move |this, _, _, cx| {
                            if !this.checkout_writing
                                && let Some(r) = this.checkout.as_mut().filter(|r| r.pending.is_none() && r.feed.valid(i, &ticket))
                            {
                                toggle(&mut r.checked, i, digest, n, count);
                                r.selection_changed(cx);
                                cx.notify();
                            }
                        }))
                    }),
            )
            .child(controls)
            .into_any_element(),
    )
}

#[cfg(test)]
mod tests {
    use super::*;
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
