use super::*;
use crate::model::RowKind;
use gpui::{AnyElement, MouseDownEvent};

pub(super) const MENU: &str = "checkout-file-menu";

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
            r.select_file(i, shift, cx);
            if !shift || previous != r.checked.len() {
                r.selection_changed(cx)
            }
        } else {
            r.anchor = Some(i);
        }
        if r.current != Some(i) {
            self.preview_checkout(i, cx);
        }
        cx.notify();
    }

    pub(super) fn confirm_checkout_discard(&mut self, targets: Selection, cx: &mut Context<Self>) {
        if self.checkout_writing {
            return;
        }
        let Some(r) = self.checkout.as_mut().filter(|r| r.pending.is_none()) else { return };
        let Some(&first) = targets.keys().next() else { return };
        r.pending = Some(targets);

        r.menu = None;
        r.error = None;
        if r.current != Some(first) {
            self.preview_checkout(first, cx);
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
                    this.confirm_checkout_discard(Selection::from([(i, Pick::File)]), cx);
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
                        this.confirm_checkout_discard(selected.clone(), cx);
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

pub(super) fn hunk(shell: &Shell, i: usize, diff: &Arc<Diff>, headers: &[usize], n: usize, cx: &mut Context<Shell>) -> Option<AnyElement> {
    let r = shell.checkout.as_ref().filter(|r| r.current == Some(i) && Arc::ptr_eq(&r.diff, diff))?;
    let digest = r.hunk_digest?;
    let selected = match r.selection().get(&i) {
        Some(Pick::File) => true,
        Some(Pick::Hunks { ids, digest: d }) => *d == digest && ids.contains(&n),
        None => false,
    };
    let enabled = r.pending.is_none() && !shell.checkout_writing;
    let ticket = diff.clone();
    let target = ticket.clone();
    let count = headers.len();
    let label = diff.rows[headers[n]].text.clone();
    Some(
        div()
            .h(px(super::super::review::ROW))
            .w_full()
            .flex()
            .items_center()
            .gap(px(10.))
            .px(px(14.))
            .bg(theme::alpha(theme::cyan(), if selected { 0.13 } else { 0.06 }))
            .child(
                action_if(("select-hunk", n), enabled)
                    .flex()
                    .flex_1()
                    .min_w_0()
                    .h_full()
                    .items_center()
                    .gap(px(10.))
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
                        d.on_click(cx.listener(move |this, _, _, cx| {
                            if !this.checkout_writing
                                && let Some(r) = this
                                    .checkout
                                    .as_mut()
                                    .filter(|r| r.pending.is_none() && r.current == Some(i) && Arc::ptr_eq(&ticket, &r.diff))
                            {
                                toggle(&mut r.checked, i, digest, n, count);
                                r.selection_changed(cx);
                                cx.notify();
                            }
                        }))
                    }),
            )
            .when(enabled, |d| {
                d.child(
                    action(("discard-hunk", n))
                        .flex_none()
                        .text_size(px(11.5))
                        .text_color(theme::muted())
                        .hover(|s| s.text_color(theme::danger()))
                        .child("Discard hunk…")
                        .on_click(cx.listener(move |this, _, _, cx| {
                            if this.checkout.as_ref().is_some_and(|r| r.current == Some(i) && Arc::ptr_eq(&target, &r.diff)) {
                                this.confirm_checkout_discard(Selection::from([(i, Pick::Hunks { digest, ids: [n].into() })]), cx);
                            }
                        })),
                )
            })
            .into_any_element(),
    )
}

#[cfg(test)]
mod tests {
    use super::*;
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
