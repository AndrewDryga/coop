use super::*;
use gpui::{AnyElement, MouseDownEvent};

pub(super) const MENU: &str = "checkout-file-menu";

pub(super) fn single_hunk(targets: &Selection) -> bool {
    targets.len() == 1 && matches!(targets.values().next(), Some(Pick::Hunks { ids, .. }) if ids.len() == 1)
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
    /// The highlighted rows' files: a renamed row gives both of its paths.
    pub(super) fn highlighted_files(&self) -> Selection {
        self.with_old_paths(self.highlights.files.iter().map(|&i| (i, Pick::File)).collect())
    }

    /// The files the open discard question names, only while they are still exactly the
    /// highlighted files. Another selection closes the question: Discard never reaches a set
    /// it did not name.
    pub(super) fn discard_named(&self) -> Option<&Selection> {
        still_named(self.menu.as_ref().and_then(|(_, named)| named.as_ref()), &self.highlighted_files())
    }
}

fn still_named<'a>(named: Option<&'a Selection>, highlighted: &Selection) -> Option<&'a Selection> {
    named.filter(|named| !named.is_empty() && *named == highlighted)
}

impl Shell {
    /// The file menu asks its discard question (`confirm_was_open` focuses its Cancel).
    pub(crate) fn asking_file_discard(&self) -> bool {
        self.run_menu == Some(MENU) && self.checkout.as_ref().is_some_and(|r| r.discard_named().is_some())
    }

    pub(super) fn stage_file(&mut self, ticket: &Arc<Snapshot>, i: usize, cx: &mut Context<Self>) {
        let Some(r) = self.checkout.as_mut().filter(|r| Arc::ptr_eq(&r.snapshot, ticket)) else { return };
        if self.checkout_writing || r.loading || !r.snapshot.files[i].selectable() {
            return;
        }
        // A renamed row takes the path it left too, so a commit never holds half a rename by accident.
        let pairs = r.snapshot.rename_pairs();
        let old = pairs.get(&i).copied();
        if r.row_staged(i, &pairs) == (true, false) {
            r.checked.remove(&i);
            old.map(|o| r.checked.remove(&o));
        } else {
            r.checked.insert(i, Pick::File);
            old.map(|o| r.checked.insert(o, Pick::File));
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

    /// Space on the file the diff shows: it joins the selection or leaves it, as a Control-click
    /// does; with `run`, every file from the last one clicked to it, as a Shift-click does.
    pub(crate) fn checkout_pick(&mut self, run: bool, cx: &mut Context<Self>) {
        let at = self.checkout.as_ref().filter(|r| !r.loading).and_then(|r| Some((r.snapshot.clone(), r.feed.current_file()?)));
        if let Some((ticket, i)) = at {
            self.checkout_click(&ticket, i, !run, run, cx);
        }
    }

    /// Control-Return: the file menu of the file the diff shows, opened at its row. False when no
    /// such row is drawn.
    pub(crate) fn checkout_row_menu(&mut self, cx: &mut Context<Self>) -> bool {
        let Some((ticket, i)) = self.checkout.as_ref().filter(|r| !r.loading).and_then(|r| Some((r.snapshot.clone(), r.feed.current_file()?))) else {
            return false;
        };
        let Some(at) = self.row_menu_at.get() else { return false };
        self.checkout_menu(&ticket, i, at, cx);
        self.run_menu == Some(MENU)
    }

    /// The file menu of a right click, also opened by a row's More button from the keyboard.
    pub(super) fn checkout_menu(&mut self, ticket: &Arc<Snapshot>, i: usize, at: gpui::Point<gpui::Pixels>, cx: &mut Context<Self>) {
        if self.checkout_writing {
            return;
        }
        let Some(r) = self.checkout.as_mut().filter(|r| Arc::ptr_eq(&r.snapshot, ticket) && !r.loading) else { return };
        r.highlights.target(i);
        r.menu = Some((at, None));
        self.run_menu = Some(MENU);
        cx.notify();
    }
}

/// The question names one file by its name, drawn as `path_line` gives it; several by their count.
fn discard_question(count: usize, new: usize, name: &str) -> String {
    let name = crate::model::path_line(name);
    match (count, new) {
        (1, 0) => format!("Discard changes to {name}?"),
        (1, _) => format!("Delete new file {name}?"),
        (_, 0) => format!("Discard changes to {count} files?"),
        _ if new == count => format!("Delete {count} new files?"),
        _ => {
            let files = if new == 1 { "file" } else { "files" };
            let rest = count - new;
            let others = if rest == 1 { "other" } else { "others" };
            format!("Delete {new} new {files} and discard changes to {rest} {others}?")
        }
    }
}

pub(super) fn menu(r: &Review, busy: bool, confirm_focus: &gpui::FocusHandle, cx: &mut Context<Shell>) -> Option<AnyElement> {
    let (position, _) = r.menu.as_ref()?;
    let position = *position;
    let named = r.discard_named().cloned();
    let targets = named.clone().unwrap_or_else(|| r.highlighted_files());
    // A renamed row holds two paths and reads as one file: the count and the words go by rows.
    let pairs = r.snapshot.rename_pairs();
    let left: BTreeSet<usize> = pairs.values().copied().collect();
    let rows: Vec<usize> = targets.keys().copied().filter(|i| !left.contains(i)).collect();
    let &first = rows.first()?;
    let count = rows.len();
    let renamed = (count == 1).then(|| pairs.get(&first).copied()).flatten();
    let ticket = r.snapshot.clone();
    let mut card = crate::pieces::menu_card(MENU, if named.is_some() { theme::MENU_LIST } else { theme::MENU_PICKER }, cx);
    if named.is_some() {
        // The shared question: Cancel takes the keyboard, so Return keeps the files.
        let new = rows.iter().filter(|&&i| ticket.files[i].is_new() && !pairs.contains_key(&i)).count();
        let path = &ticket.files[first].path;
        let name = path.rsplit('/').next().unwrap_or(path);
        let title = match renamed {
            Some(_) => format!("Discard the rename to {}?", crate::model::path_line(name)),
            None => discard_question(count, new, name),
        };
        let detail = div()
            .when(count == 1 && path.contains('/'), |d| d.child(div().min_w_0().clipped_path(crate::model::path_line(path))))
            .child(if count == 1 { "You can restore it from Discarded changes." } else { "You can restore them from Discarded changes." });
        let cancel = button("cancel-files", "Cancel", false).track_focus(confirm_focus).on_click(cx.listener(|shell, _, _, cx| {
            if let Some(r) = shell.checkout.as_mut() {
                r.menu = None;
            }
            shell.shut_run_menu(cx)
        }));
        let act = if busy {
            idle_button("discard-files", "Discard", "Wait for Git to finish.")
        } else {
            danger_button("discard-files", "Discard").on_click(cx.listener(move |shell, _, _, cx| {
                // Only the files this card named, still highlighted, on the snapshot it was drawn from.
                if shell.checkout.as_ref().is_some_and(|r| {
                    Arc::ptr_eq(&r.snapshot, &ticket)
                        && r.menu.as_ref().is_some_and(|(at, _)| *at == position)
                        && r.discard_named() == Some(&targets)
                }) {
                    shell.shut_run_menu(cx);
                    shell.write_checkout(Edit::DiscardFiles(targets.clone()), cx);
                }
            }))
        };
        card = card.p(px(0.)).border_0().child(confirm_card(
            Tone::Fail,
            title,
            detail,
            cancel,
            act,
        ));
    } else {
        let all = targets.keys().all(|i| r.feed.fully_staged(*i, r.checked.get(i)));
        let verb = if all { "Unstage" } else { "Stage" };
        let what = if count == 1 { "file".to_owned() } else { format!("{count} files") };
        let discard = if renamed.is_some() {
            "Discard rename…".to_owned()
        } else if count == 1 && ticket.files[first].is_new() {
            "Discard new file…".to_owned()
        } else if count == 1 {
            "Discard changes…".to_owned()
        } else {
            format!("Discard changes to {what}…")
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
            // One path of a rename alone, for the commit that needs it: the row's box takes both.
            .when_some(renamed, |card, old| {
                let only = |id: &'static str, label: String, keep: usize, drop: usize, cx: &mut Context<Shell>| {
                    let (check, selected) = (ticket.clone(), targets.clone());
                    menu_row(id, None, label, None, false).on_click(cx.listener(move |shell, _, _, cx| {
                        shell.shut_run_menu(cx);
                        if let Some(r) = shell.checkout.as_mut().filter(|r| {
                            !shell.checkout_writing && !r.loading && Arc::ptr_eq(&r.snapshot, &check) && r.highlighted_files() == selected
                        }) {
                            r.checked.remove(&drop);
                            r.checked.insert(keep, Pick::File);
                            r.selection_changed(cx);
                            cx.notify();
                        }
                    }))
                };
                let short = |i: usize| {
                    let path = ticket.files[i].shown();
                    crate::model::path_line(path.rsplit('/').next().unwrap_or(path))
                };
                card.child(only("stage-new-path", format!("Stage only the new file {}", short(first)), first, old, cx))
                    .child(only("stage-old-path", format!("Stage only the removal of {}", short(old)), old, first, cx))
            })
            .child(menu_row("discard-file", None, discard, None, false).text_color(theme::danger()).on_click(cx.listener(
                move |shell, _, _, cx| {
                    if let Some(r) =
                        shell.checkout.as_mut().filter(|r| Arc::ptr_eq(&r.snapshot, &ticket) && r.highlighted_files() == targets)
                    {
                        r.menu = Some((position, Some(targets.clone())));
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
        action_if(id, active).flex().items_center().justify_center().h(px(super::super::review::ROW - 5.)).rounded(px(theme::RADIUS_4))
    };
    let jump = |back: bool, cx: &mut Context<Shell>| {
        let to = r.feed.neighbor(i, n, back);
        let from = preview.clone();
        let (name, glyph) = if back { ("up", Glyph::Up) } else { ("down", Glyph::Down) };
        let (label, why) = if back { ("Previous hunk", "This is the first hunk") } else { ("Next hunk", "This is the last hunk") };
        // Inline: the toolbar is one diff row high.
        IconSize::INLINE.button_if(name, glyph, label, to.is_some(), why).when_some(to, |d, to| {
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
        .gap(px(theme::SPACE_4))
        .when(staged, |d| d.text_color(theme::cyan()).child(icon(Glyph::Ticked, theme::ICON_XS, theme::cyan())))
        .child(if staged { "Staged" } else { "Stage" })
        .map(|d| {
            if enabled {
                d.tipped(format!(
                    "{}\n{range}",
                    if staged { "Removes this hunk from the next commit" } else { "Adds this hunk to the next commit" }
                ))
            } else {
                disabled(d, stage_why(true, r.loading))
            }
        })
        .when(enabled, |d| {
            d.hover(|s| s.bg(theme::wash_control_hover())).on_click(cx.listener(move |this, _, _, cx| {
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
        .ml(px(theme::SPACE_8))
        .mr(px(theme::SPACE_12))
        .px(px(theme::SPACE_2))
        // A tab that stands on the diff's first line: round at the top, open at the bottom.
        .rounded_t(px(theme::RADIUS_6))
        .bg(theme::raised())
        .border_x_1()
        .border_t_1()
        .border_color(theme::border_control())
        .font_family(theme::SANS)
        .type_sm()
        .line_height(px(theme::LINE_XS)) // tighter: a compact menu under the selection
        .font_weight(FontWeight::MEDIUM)
        .text_color(theme::text())
        .child(select)
        .when(enabled, |d| {
            d.child(
                tool("discard-hunk", true)
                    .px(px(theme::SPACE_8))
                    .hover(|s| s.bg(theme::alpha(theme::danger(), 0.12)).text_color(theme::danger()))
                    .child("Discard")
                    .tipped("You can restore it from Discarded changes.")
                    .on_click(cx.listener(move |this, _, _, cx| {
                        if this.checkout.as_ref().is_some_and(|r| r.feed.valid(i, &target)) {
                            this.write_checkout(Edit::Discard(Selection::from([(i, Pick::Hunks { digest, ids: [n].into() })])), cx);
                        }
                    })),
            )
        })
        .child(div().w(px(1.)).h(px(12.)).mx(px(theme::SPACE_4)).bg(theme::border_control()))
        // Up (previous) before down (next), as every other pair of arrows.
        .child(jump(true, cx))
        .child(jump(false, cx));
    Some(controls.into_any_element())
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn discard_questions_summarize_the_whole_selection() {
        assert_eq!(discard_question(1, 0, "quota.rs"), "Discard changes to quota.rs?");
        assert_eq!(discard_question(1, 1, "notes.md"), "Delete new file notes.md?");
        // A name is drawn as the other diff views draw it: no newline or reordering character.
        assert_eq!(discard_question(1, 0, "a\nb\u{202e}c"), "Discard changes to a\u{240a}b\u{fffd}c?");
        assert_eq!(discard_question(2, 2, "x"), "Delete 2 new files?");
        assert_eq!(discard_question(2, 1, "x"), "Delete 1 new file and discard changes to 1 other?");
        assert_eq!(discard_question(100, 0, "x"), "Discard changes to 100 files?");
        assert_eq!(discard_question(100, 2, "x"), "Delete 2 new files and discard changes to 98 others?");
        assert_eq!(discard_question(100, 100, "x"), "Delete 100 new files?");
    }

    /// The discard runs only for the set its question named: another selection, or no
    /// question, names nothing.
    #[test]
    fn the_discard_question_names_only_the_files_still_highlighted() {
        let named: Selection = [(1, Pick::File), (3, Pick::File)].into();
        assert_eq!(still_named(Some(&named), &named.clone()), Some(&named));
        let fewer: Selection = [(1, Pick::File)].into();
        assert_eq!(still_named(Some(&named), &fewer), None);
        let more: Selection = [(1, Pick::File), (2, Pick::File), (3, Pick::File)].into();
        assert_eq!(still_named(Some(&named), &more), None);
        assert_eq!(still_named(None, &named), None);
        assert_eq!(still_named(Some(&Selection::new()), &Selection::new()), None);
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
