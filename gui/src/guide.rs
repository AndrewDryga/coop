//! The held guide: while Control alone is held, every panel on screen is outlined and gets a card
//! of the keys that work in it now. Nothing is pressed from it: any key closes it and then does
//! what it does without the guide.

use gpui::{Bounds, Div, FontWeight, Pixels, div, prelude::*, px};

use crate::keys::{Place, Row};
use crate::panels::Panel;
use crate::theme;
use crate::ui::*;

/// How long Control is held alone before the guide shows, in seconds.
pub const GUIDE_HOLD: f64 = 0.3;

/// The hold of Control, as the window's modifiers and keys tell it.
#[derive(Clone, Copy, Debug, Default)]
pub struct Hold {
    /// When Control went down alone.
    down: Option<f64>,
    /// A key, another modifier, a mouse press or a window that lost the keyboard ended this hold:
    /// nothing shows until Control is released and pressed again.
    spoiled: bool,
    up: bool,
}

impl Hold {
    /// The modifiers as they are at `now`: `control` is down, `others` says another modifier is.
    /// Returns whether the guide changed between shown and hidden.
    pub fn held(&mut self, control: bool, others: bool, now: f64) -> bool {
        let before = self.up;
        if !control {
            *self = Self::default();
        } else if others {
            // Control pressed while another modifier was down is a shortcut until Control is let
            // go, also when the other one is let go first.
            self.down.get_or_insert(now);
            self.close();
        } else {
            let since = *self.down.get_or_insert(now);
            self.up = !self.spoiled && now - since >= GUIDE_HOLD;
        }
        before != self.up
    }

    /// A key, a mouse press or the window going behind another: the guide closes and this hold
    /// shows nothing more. Returns whether it was up.
    pub fn close(&mut self) -> bool {
        let was = self.up;
        if self.down.is_some() || was {
            self.spoiled = true;
        }
        self.up = false;
        was
    }

    pub fn up(&self) -> bool {
        self.up
    }

    /// Whether Control is down in a hold that may still show the guide: the window asks the
    /// modifiers again soon.
    pub fn waits(&self) -> bool {
        self.down.is_some() && !self.spoiled && !self.up
    }
}

/// Whether VoiceOver runs: it uses Control alone to stop speech, so the guide stays away.
pub fn voice_over() -> bool {
    use objc2::msg_send;
    use objc2::runtime::{AnyClass, AnyObject, Bool};
    let Some(class) = AnyClass::get(c"NSWorkspace") else { return false };
    // SAFETY: both are documented AppKit calls with these signatures, on the main thread.
    unsafe {
        let shared: *mut AnyObject = msg_send![class, sharedWorkspace];
        if shared.is_null() {
            return false;
        }
        let on: Bool = msg_send![shared, isVoiceOverEnabled];
        on.as_bool()
    }
}

/// A rectangle in the window: left, top, width, height.
pub type Rect = (f32, f32, f32, f32);

pub fn rect(b: Bounds<Pixels>) -> Rect {
    (f32::from(b.left()), f32::from(b.top()), f32::from(b.size.width), f32::from(b.size.height))
}

/// What the guide draws from.
pub struct Seen {
    pub window: (f32, f32),
    /// Where each panel is drawn, by `Panel::ix`. `None` for one that is not on screen.
    pub panels: [Option<Rect>; 4],
    pub places: [Place; 4],
    pub names: [&'static str; 4],
    /// The panel that has the keyboard.
    pub at: Panel,
    /// A menu or a sheet has the keyboard: only its card is drawn.
    pub top: Option<Place>,
}

/// One card of the guide.
#[derive(Clone, Debug, PartialEq)]
pub struct Card {
    /// The panel it is for. `None` for the card of a menu or a sheet.
    pub panel: Option<Panel>,
    /// Its number in Control-Tab order, from 1.
    pub number: usize,
    pub name: &'static str,
    /// Where Control-Tab goes from this panel.
    pub next: String,
    pub rows: Vec<Row>,
    pub rect: Rect,
    /// The panel's part of the window that nothing covers: its outline.
    pub outline: Rect,
    pub here: bool,
}

/// The most rows a card has.
pub const ROWS_MOST: usize = 5;
/// A detail narrower than this holds what the person must read (a task, a request): no card covers it.
pub const NARROW: f32 = 520.;
/// The room kept free along the window's bottom for the row of keys that work everywhere.
const FOOT: f32 = 52.;
const CARD: f32 = 300.;
const GAP: f32 = 12.;

fn tall(rows: usize) -> f32 {
    24. + 32. + rows as f32 * 28. - 8.
}

fn overlaps(a: Rect, b: Rect) -> bool {
    a.0 < b.0 + b.2 && b.0 < a.0 + a.2 && a.1 < b.1 + b.3 && b.1 < a.1 + a.3
}

/// The cards of the window as it is, in Control-Tab order, each inside the window and clear of
/// the others and of a narrow detail.
pub fn cards(seen: &Seen) -> Vec<Card> {
    let (ww, wh) = seen.window;
    let floor = wh - FOOT;
    if let Some(place) = seen.top {
        let rows: Vec<Row> = crate::keys::rows(place).iter().take(ROWS_MOST).copied().collect();
        let name = if place == Place::Menu { "While this menu is open" } else { "While this sheet is open" };
        let h = tall(rows.len());
        let wide = CARD.min(ww - 2. * GAP);
        let at = ((ww - wide) / 2., (floor - h).max(GAP), wide, h);
        return vec![Card { panel: None, number: 0, name, next: String::new(), rows, rect: at, outline: (0., 0., 0., 0.), here: true }];
    }
    let order = [Panel::Sidebar, Panel::Page, Panel::Detail, Panel::Drawer];
    let shown: Vec<Panel> = order.into_iter().filter(|p| seen.panels[p.ix()].is_some()).collect();
    let detail = seen.panels[Panel::Detail.ix()];
    let drawer = seen.panels[Panel::Drawer.ix()];
    let narrow = detail.filter(|d| d.2 < NARROW);
    let mut out: Vec<Card> = Vec::new();
    for (i, panel) in shown.iter().copied().enumerate() {
        let Some((l, t, w, h)) = seen.panels[panel.ix()] else { continue };
        // The part of the panel that nothing drawn over it covers.
        let (l, t, w, h) = match panel {
            Panel::Page => {
                let right = detail.map_or(l + w, |d| d.0.min(l + w));
                let bottom = drawer.map_or(t + h, |d| d.1.min(t + h));
                (l, t, right - l, bottom - t)
            }
            Panel::Detail => (l, t, w, drawer.map_or(h, |d| (d.1 - t).min(h))),
            _ => (l, t, w, h),
        };
        let rows: Vec<Row> = crate::keys::rows(seen.places[panel.ix()]).iter().take(ROWS_MOST).copied().collect();
        let wide = (w - 2. * GAP).min(if panel == Panel::Sidebar { 232. } else { CARD }).max(180.);
        let th = tall(rows.len());
        let bottom = (t + h).min(floor);
        // Along the bottom of each panel, so its title, tabs and first rows stay in view.
        let (x, y) = match panel {
            Panel::Sidebar => (l + 8., bottom - th - GAP),
            Panel::Drawer => (l + 16., t + 48.),
            // What a narrow detail holds must be read: its card sits just left of it.
            Panel::Detail if w < NARROW => (l - wide - GAP, bottom - th - GAP),
            Panel::Page if narrow.is_some() => (l + 24., bottom - th - GAP),
            _ => (l + (w - wide) / 2., bottom - th - GAP),
        };
        let mut at = (x.clamp(GAP.min(ww - wide), (ww - wide - GAP).max(0.)), y.clamp(GAP, (floor - th).max(GAP)), wide, th);
        // Clear of the cards before it and of a narrow detail: to the left of what it meets, else above it.
        for _ in 0..8 {
            let Some(met) = out.iter().map(|c| c.rect).chain(narrow).find(|r| overlaps(at, *r)) else { break };
            // Left of what it meets, above it, under it or right of it: the first that is in
            // the window and meets nothing drawn before.
            let free = |r: Rect| {
                r.0 >= 0. && r.1 >= GAP && r.0 + r.2 <= ww && r.1 + r.3 <= floor && out.iter().all(|c| !overlaps(r, c.rect)) && narrow.is_none_or(|d| !overlaps(r, d))
            };
            let tries = [(met.0 - wide - GAP, at.1), (at.0, met.1 - th - GAP), (at.0, met.1 + met.3 + GAP), (met.0 + met.2 + GAP, at.1)];
            match tries.into_iter().map(|(x, y)| (x, y, wide, th)).find(|r| free(*r)) {
                Some(r) => at = r,
                None => break,
            }
        }
        let next = if shown.len() == 1 {
            String::new()
        } else if i + 1 == shown.len() {
            "⌃⇥ back to 1".to_string()
        } else {
            format!("⌃⇥ to {}", i + 2)
        };
        out.push(Card { panel: Some(panel), number: i + 1, name: seen.names[panel.ix()], next, rows, rect: at, outline: (l, t, w, h), here: seen.at == panel });
    }
    out
}

/// A key cap: ivory with the page's colour for its letters.
fn cap(key: &str) -> Div {
    div()
        .h(px(20.))
        .px(px(theme::SPACE_6))
        .flex_none()
        .flex()
        .items_center()
        .rounded(px(theme::RADIUS_4))
        .bg(theme::text())
        .text_color(theme::bg())
        .type_sm()
        .font_weight(FontWeight::SEMIBOLD)
        .whitespace_nowrap()
        .child(key.to_string())
}

fn card(c: &Card) -> Div {
    let head = div()
        .pb(px(theme::SPACE_2))
        .flex()
        .items_center()
        .gap(px(theme::SPACE_8))
        .when(c.panel.is_some(), |d| {
            d.child(
                div()
                    .size(px(22.))
                    .flex_none()
                    .flex()
                    .items_center()
                    .justify_center()
                    .rounded_full()
                    .border_1()
                    .border_color(theme::cyan())
                    .when(c.here, |d| d.bg(theme::cyan()))
                    .text_color(if c.here { theme::bg() } else { theme::cyan() })
                    .type_sm()
                    .font_weight(FontWeight::SEMIBOLD)
                    .child(c.number.to_string()),
            )
        })
        .child(div().type_md().font_weight(FontWeight::SEMIBOLD).text_color(theme::text()).whitespace_nowrap().child(c.name))
        .child(div().flex_1())
        .child(div().type_sm().text_color(theme::muted()).whitespace_nowrap().child(c.next.clone()));
    div()
        .absolute()
        .left(px(c.rect.0))
        .top(px(c.rect.1))
        .w(px(c.rect.2))
        .p(px(theme::SPACE_12))
        .flex()
        .flex_col()
        .gap(px(theme::SPACE_8))
        .rounded(px(theme::RADIUS_10))
        .bg(theme::surface())
        .border_1()
        .border_color(theme::border_float())
        .child(head)
        .children(c.rows.iter().map(|r| {
            div()
                .h(px(20.))
                .flex()
                .items_center()
                .gap(px(theme::SPACE_8))
                .child(div().w(px(78.)).flex_none().flex().justify_end().child(cap(r.keys)))
                .child(div().min_w_0().type_sm().text_color(theme::text()).truncate().child(r.words))
        }))
}

/// The guide's layer over the window.
pub fn layer(seen: &Seen) -> gpui::Deferred {
    let (ww, wh) = seen.window;
    let cards = cards(seen);
    let under = seen.top.is_some();
    let mut root = div().absolute().top_0().left_0().w(px(ww)).h(px(wh));
    // A sheet dims the page itself, and a menu has to stay bright: only the panels are dimmed.
    if !under {
        root = root.child(div().absolute().top_0().left_0().size_full().bg(theme::bg().opacity(0.62))); // opacity: the page stays recognisable under the guide
    }
    for c in &cards {
        if c.panel.is_some() {
            let (l, t, w, h) = c.outline;
            let frame = div().absolute().left(px(l + 3.)).top(px(t + 3.)).w(px((w - 6.).max(0.))).h(px((h - 6.).max(0.))).rounded(px(theme::RADIUS_10));
            root = root.child(if c.here {
                frame.border_2().border_color(theme::cyan())
            } else {
                frame.border_1().border_color(theme::text().opacity(0.45)) // opacity: a quiet outline beside the cyan one
            });
        }
    }
    for c in &cards {
        root = root.child(card(c));
    }
    if !under {
        let everywhere = div()
            .h(px(34.))
            .px(px(theme::SPACE_12))
            .flex()
            .items_center()
            .gap(px(theme::SPACE_16))
            .rounded(px(theme::RADIUS_10))
            .bg(theme::surface())
            .border_1()
            .border_color(theme::border_float())
            .children(crate::keys::GUIDE_EVERYWHERE.iter().map(|r| {
                div().flex().flex_none().items_center().gap(px(theme::SPACE_6)).child(cap(r.keys)).child(div().type_sm().text_color(theme::text()).whitespace_nowrap().child(r.short.unwrap_or(r.words)))
            }));
        // Centred in the page, beside a narrow detail and not over it.
        let right = seen.panels[Panel::Detail.ix()].filter(|d| d.2 < NARROW).map_or(ww, |d| d.0);
        root = root.child(div().absolute().left(px(RAIL)).w(px((right - RAIL).max(0.))).top(px(wh - 44.)).flex().justify_center().child(everywhere));
    }
    gpui::deferred(root).with_priority(90)
}

#[cfg(test)]
mod tests {
    use super::*;

    /// Control down and 299 ms shows nothing, 300 ms shows it, release closes it, a tap shows nothing.
    #[test]
    fn the_guide_shows_after_the_hold_and_closes_on_release() {
        let mut h = Hold::default();
        assert!(!h.held(true, false, 10.0));
        assert!(!h.held(true, false, 10.299) && !h.up());
        assert!(h.held(true, false, 10.3) && h.up());
        assert!(h.held(false, false, 10.5) && !h.up());
        // A tap.
        h.held(true, false, 20.0);
        h.held(false, false, 20.1);
        assert!(!h.held(true, false, 20.2) && !h.up(), "a second press starts its own hold");
        h.held(false, false, 20.25);
        assert!(!h.held(false, false, 21.0) && !h.up());
    }

    /// A key while Control is down ends the hold, before or after the guide shows, and the guide
    /// comes back only after a release.
    #[test]
    fn a_key_ends_the_hold_until_control_is_released() {
        let mut h = Hold::default();
        h.held(true, false, 0.0);
        assert!(!h.close(), "the guide was not up yet");
        assert!(!h.held(true, false, 1.0) && !h.up(), "a letter at 100 ms: nothing even after 300 ms");
        h.held(false, false, 1.1);
        h.held(true, false, 2.0);
        assert!(h.held(true, false, 2.4) && h.up());
        assert!(h.close() && !h.up(), "a key while it is up closes it");
        assert!(!h.held(true, false, 3.0) && !h.up());
        h.held(false, false, 3.1);
        h.held(true, false, 4.0);
        assert!(h.held(true, false, 4.31), "a new hold shows it again");
    }

    /// Control with Shift, Option or Command shows nothing, also when the other key is let go first.
    #[test]
    fn another_modifier_shows_nothing() {
        let mut h = Hold::default();
        h.held(true, true, 0.0);
        assert!(!h.held(true, true, 1.0) && !h.up());
        assert!(!h.held(true, false, 2.0) && !h.up());
        assert!(!h.held(true, false, 2.5) && !h.up(), "nor later in the same hold");
        // The other modifier after the guide is up closes it.
        let mut h = Hold::default();
        h.held(true, false, 0.0);
        assert!(h.held(true, false, 0.4));
        assert!(h.held(true, true, 0.5) && !h.up());
        // With nothing held, a close leaves nothing to undo.
        let mut h = Hold::default();
        assert!(!h.close());
        h.held(true, false, 0.0);
        assert!(h.held(true, false, 0.31), "a close with no key held spoils no later hold");
    }

    fn place_of(panel: Panel, detail: Place) -> Place {
        match panel {
            Panel::Sidebar => Place::Sidebar,
            Panel::Page => Place::Board,
            Panel::Detail => detail,
            Panel::Drawer => Place::Agent,
        }
    }

    fn windows() -> Vec<Seen> {
        let mut out = Vec::new();
        for (ww, wh) in [(1100., 700.), (1280., 800.), (1440., 900.), (1920., 1200.)] {
            for detail in [None, Some((420., Place::Task)), Some((420., Place::Request)), Some((ww - RAIL - 380., Place::ForkDiff))] {
                for drawer in [None, Some(260.), Some(480.)] {
                    for at in [Panel::Sidebar, Panel::Page, Panel::Detail, Panel::Drawer] {
                        let mut panels = [Some((0., 0., RAIL, wh)), Some((RAIL, 0., ww - RAIL, wh)), None, None];
                        if let Some((w, _)) = detail {
                            panels[Panel::Detail.ix()] = Some((ww - w, 0., w, wh));
                        }
                        if let Some(h) = drawer {
                            panels[Panel::Drawer.ix()] = Some((RAIL, wh - h, ww - RAIL, h));
                        }
                        let kind = detail.map_or(Place::Task, |d| d.1);
                        let places = [Panel::Sidebar, Panel::Page, Panel::Detail, Panel::Drawer].map(|p| place_of(p, kind));
                        out.push(Seen { window: (ww, wh), panels, places, names: ["Sidebar", "Board", "Task", "Super Agent"], at, top: None });
                    }
                }
            }
        }
        out
    }

    /// For every window shape: at most five rows a card, every card inside the window, no two
    /// overlap, and none over a narrow detail.
    #[test]
    fn cards_stay_in_the_window_and_clear_of_each_other() {
        for seen in windows() {
            let cards = cards(&seen);
            let shown = seen.panels.iter().flatten().count();
            assert_eq!(cards.len(), shown, "one card per panel on screen");
            let (ww, wh) = seen.window;
            let narrow = seen.panels[Panel::Detail.ix()].filter(|d| d.2 < NARROW);
            for (i, c) in cards.iter().enumerate() {
                let (x, y, w, h) = c.rect;
                let what = format!("{:?} in {ww}x{wh} with {:?}", c.panel, seen.panels);
                assert!(c.rows.len() <= ROWS_MOST && !c.rows.is_empty(), "{what}");
                assert!(x >= 0. && y >= 0. && x + w <= ww && y + h <= wh, "outside the window: {:?} {what}", c.rect);
                assert_eq!(c.number, i + 1);
                for other in &cards[i + 1..] {
                    assert!(!overlaps(c.rect, other.rect), "{:?} and {:?} overlap: {:?} {:?} {what}", c.panel, other.panel, c.rect, other.rect);
                }
                if let Some(d) = narrow {
                    assert!(!overlaps(c.rect, d), "{:?} covers the narrow detail: {:?} {what}", c.panel, c.rect);
                }
            }
            assert_eq!(cards.iter().filter(|c| c.here).count(), usize::from(seen.panels[seen.at.ix()].is_some()));
            assert_eq!(cards.last().map(|c| c.next.as_str()), Some("⌃⇥ back to 1"));
        }
    }

    /// Under a sheet or a menu exactly one card is drawn, with that layer's keys.
    #[test]
    fn a_menu_or_a_sheet_has_the_only_card() {
        for top in [Place::Menu, Place::Sheet] {
            let mut seen = windows().remove(7);
            seen.top = Some(top);
            let cards = cards(&seen);
            assert_eq!(cards.len(), 1);
            assert_eq!(cards[0].panel, None);
            assert_eq!(cards[0].rows, crate::keys::rows(top).iter().take(ROWS_MOST).copied().collect::<Vec<_>>());
        }
    }

    /// The keys line names only keys the focused panel's card also has, or the two it always ends with.
    #[test]
    fn the_keys_line_is_part_of_the_focused_card() {
        for seen in windows() {
            let place = seen.places[seen.at.ix()];
            let rows = crate::keys::rows(place);
            for (keys, _) in crate::keys::line(place) {
                let own = rows.iter().any(|r| r.keys == keys);
                assert!(own || keys == crate::keys::NEXT_PANEL.keys || keys == crate::keys::ALL_KEYS.keys, "{place:?}: the line names {keys}");
            }
        }
    }
}
