//! Scrolling areas: a `Scroll` place, the shared scrollbar, and which area the wheel moves.

use std::cell::{Cell, RefCell};
use std::rc::Rc;
use std::time::Duration;
use gpui::prelude::*;
use gpui::{Bounds, Context, Div, IntoElement, Pixels, ScrollHandle, Stateful, div, point, px, size};
use crate::theme;
use crate::ui::*;

/// A scrolling area's place, and where the pointer took hold of its scrollbar:
/// the pointer's height then, and how far the area was scrolled.
#[derive(Clone, Default)]
pub struct Scroll {
    pub handle: ScrollHandle,
    pub(crate) grab: Rc<Cell<Option<(Pixels, Pixels)>>>,
    /// Where the area stood when it was last drawn or last took a wheel event.
    pub(crate) rest: Rc<Cell<gpui::Point<Pixels>>>,
    pub(crate) log: Rc<Cell<Option<LogPosition>>>,
}

/// Which scrolling area the wheel moves. GPUI gives a wheel event to every scrolling area under the
/// pointer, so a list and the page around it moved together. Browsers and AppKit give a gesture to
/// one area: the innermost that can still move the way the wheel turns. That area keeps the gesture
/// to its end, so a list that reaches its last row does not start the page moving, and the page
/// under a resting pointer does not hand the gesture to a list that slides in. The next gesture is
/// decided again, and that is when the page takes over from a list at its end.
#[derive(Clone, Copy)]
struct Wheel {
    /// The area that has the gesture, as the address of its `rest`. 0 is no area.
    owner: usize,
    /// When and where the owner's last event came.
    last: std::time::Instant,
    at: gpui::Point<Pixels>,
    /// Fingers are on the trackpad, so a pause does not end the gesture.
    held: bool,
}

thread_local! {
    static WHEEL: Cell<Option<Wheel>> = const { Cell::new(None) };
    pub(crate) static TRAPS: RefCell<Option<[gpui::FocusHandle; 3]>> = const { RefCell::new(None) };
}

/// A wheel without phases (a mouse) ends its gesture with a pause this long. Chromium and Firefox
/// both end one on a pause; this is shorter than theirs, so the page follows a list sooner.
const WHEEL_PAUSE: Duration = Duration::from_millis(350);

/// A trackpad that never reports its end loses the gesture after this long.
const WHEEL_HELD: Duration = Duration::from_secs(3);

/// Ends the gesture when this event starts a new one. It runs for each event before any area sees
/// it, once for every scrollbar drawn, so it reads only what the areas wrote for earlier events.
fn wheel_begins(event: &gpui::ScrollEvent) {
    let now = std::time::Instant::now();
    let mut w = WHEEL.get().unwrap_or(Wheel { owner: 0, last: now, at: event.position, held: false });
    let moved = (event.position.x - w.at.x).abs() > px(6.) || (event.position.y - w.at.y).abs() > px(6.);
    let paused = now.duration_since(w.last) > if w.held { WHEEL_HELD } else { WHEEL_PAUSE };
    match event.touch_phase {
        gpui::TouchPhase::Started => (w.owner, w.held) = (0, true),
        gpui::TouchPhase::Moved => {}
        gpui::TouchPhase::Ended | gpui::TouchPhase::Cancelled => w.held = false,
    }
    if !event.delta.precise() {
        w.held = false; // wheel notches: a mouse, which reports no start and no end
    }
    if moved || paused {
        w.owner = 0;
    }
    WHEEL.set(Some(w));
}

/// The wheel rule for an area that keeps its own place instead of a `Scroll`: one file of a diff
/// scrolled sideways, or the list it is in. `me` names the area and is not 0; `can` says the area
/// could move the way the wheel turns. True while the area has the gesture.
pub fn wheel_owner(me: usize, can: bool, at: gpui::Point<Pixels>) -> bool {
    let Some(mut w) = WHEEL.get() else { return can };
    if w.owner == 0 && can {
        w.owner = me;
    }
    if w.owner != me {
        return false;
    }
    (w.last, w.at) = (std::time::Instant::now(), at);
    WHEEL.set(Some(w));
    true
}

/// Keep the displayed snapshot fixed while inspecting output. The live buffer
/// can rotate many times without losing a selection or resetting the count.
#[derive(Clone, Copy, Default)]
pub(crate) struct LogPosition {
    source: u64,
    seen: usize,
    pub(crate) paused: bool,
}

/// One move of a log by the keyboard or by its floating arrows.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Step {
    First,
    PageUp,
    LineUp,
    LineDown,
    PageDown,
    Last,
}

/// How far down a log stands after `step`: from `at` (0 is the first line), in an area `view`
/// tall that can scroll `max`, with rows `line` tall. A page keeps a tenth of the area in view.
pub fn stepped(step: Step, at: f32, view: f32, max: f32, line: f32) -> f32 {
    let to = match step {
        Step::First => 0.,
        Step::Last => max,
        Step::PageUp => at - view * 0.9,
        Step::PageDown => at + view * 0.9,
        Step::LineUp => at - line * 3.,
        Step::LineDown => at + line * 3.,
    };
    to.clamp(0., max.max(0.))
}

impl Scroll {
    /// A queued message or a taller composer can shrink the viewport without a new reply.
    /// Ask GPUI to pin against the next layout while the old one still tells us where we were.
    pub fn follow_chat(&self, follow: &Cell<bool>, changed: bool) {
        let pinned = self.handle.max_offset().y + self.handle.offset().y <= px(1.);
        // Scrollbar drags change the handle directly, without a wheel event.
        if self.grab.get().is_some() || (!changed && self.rest.get().y != self.handle.offset().y) {
            follow.set(pinned);
        }
        if follow.get() && (changed || pinned) && self.grab.get().is_none() {
            self.handle.scroll_to_bottom();
        }
    }

    /// Moves a log by one `step`. The last line also follows the log again.
    pub fn step(&self, step: Step, line: Pixels) {
        if step == Step::Last {
            self.log.set(None);
            return self.handle.scroll_to_bottom();
        }
        let (at, view, max) = (-self.handle.offset().y, self.handle.bounds().size.height, self.handle.max_offset().y);
        let to = px(stepped(step, f32::from(at), f32::from(view), f32::from(max), f32::from(line)));
        self.handle.set_offset(point(self.handle.offset().x, -to));
        self.rest.set(self.handle.offset());
        self.log_scrolled(to);
    }

    /// Makes a log's area one Tab stop, `stop`: the arrows, Page Up, Page Down, Home and End
    /// scroll it, and Return puts a caret in its text, `reader`, where Shift with the arrows,
    /// Command-A and Command-C select and copy. Escape there comes back to the stop.
    pub fn keyed(&self, area: Stateful<Div>, stop: &gpui::FocusHandle, reader: Option<gpui::Entity<crate::input::TextInput>>, cx: &mut Context<Shell>) -> Stateful<Div> {
        use crate::controls::Ringed;
        let go = |at: &Scroll, step: Step| {
            let at = at.clone();
            move |this: &mut Shell, up: bool, window: &mut gpui::Window, cx: &mut Context<Shell>| {
                // A menu opened over the log takes the arrows while it is open.
                if this.run_menu.is_some() && matches!(step, Step::LineUp | Step::LineDown) {
                    return this.arrow(if up { -1 } else { 1 }, window, cx);
                }
                at.step(step, window.line_height());
                cx.notify();
            }
        };
        let (up, down, page_up, page_down) = (go(self, Step::LineUp), go(self, Step::LineDown), go(self, Step::PageUp), go(self, Step::PageDown));
        let (first, last) = (go(self, Step::First), go(self, Step::Last));
        let back = stop.clone();
        area.track_focus(stop)
            .tab_index(0)
            .key_context("Log")
            .ringed(|s| s.shadow(crate::controls::focus_ring()))
            .on_action(cx.listener(move |this, _: &crate::StepUp, window, cx| up(this, true, window, cx)))
            .on_action(cx.listener(move |this, _: &crate::StepDown, window, cx| down(this, false, window, cx)))
            .on_action(cx.listener(move |this, _: &crate::StepPageUp, window, cx| page_up(this, true, window, cx)))
            .on_action(cx.listener(move |this, _: &crate::StepPageDown, window, cx| page_down(this, false, window, cx)))
            .on_action(cx.listener(move |this, _: &crate::StepFirst, window, cx| first(this, true, window, cx)))
            .on_action(cx.listener(move |this, _: &crate::StepLast, window, cx| last(this, false, window, cx)))
            .on_action(cx.listener(move |this, _: &crate::OpenStep, window, cx| {
                // Only from the stop itself: Return inside the text is the text's own.
                let Some(reader) = reader.as_ref().filter(|_| back.is_focused(window)) else { return cx.propagate() };
                this.reader_from = Some(back.clone());
                let caret = gpui::Focusable::focus_handle(reader.read(cx), cx);
                window.focus(&caret, cx);
                cx.notify();
            }))
    }

    fn log_scrolled(&self, offset: Pixels) {
        if let Some(mut log) = self.log.get() {
            log.paused = self.handle.max_offset().y - offset > px(1.);
            self.log.set(Some(log));
        }
    }

    pub(crate) fn follow(&self, source: u64, total: usize, field: &gpui::Entity<crate::input::TextInput>, cx: &mut Context<Shell>) -> bool {
        let old = self.log.get().filter(|l| l.source == source);
        let mut pos = old.unwrap_or(LogPosition { source, ..Default::default() });
        if field.read(cx).has_selection() {
            if old.is_some() {
                pos.paused = true;
            } else {
                field.update(cx, |f, cx| f.clear_selection(cx));
            }
        }
        if !pos.paused {
            if old.is_none() || pos.seen != total {
                self.handle.scroll_to_bottom();
            }
            pos.seen = total;
        }
        self.log.set(Some(pos));
        !pos.paused
    }

    pub fn paused_source(&self) -> Option<u64> {
        self.log.get().filter(|l| l.paused).map(|l| l.source)
    }

    pub fn paused_count(&self, total: usize) -> Option<usize> {
        self.log.get().filter(|l| l.paused).map(|l| total.saturating_sub(l.seen))
    }

    /// Arrows that float over a log's bottom right corner, as over a conversation: to the first
    /// line, a page up, a page down and the newest line. The last one also follows the log again,
    /// and carries a dot while lines have arrived since the log was scrolled up. They show only
    /// when the log is longer than its area. The caller's area must be `relative`.
    pub fn log_arrows(&self, key: usize, total: usize, cx: &mut Context<Shell>) -> Option<Div> {
        let max = self.handle.max_offset().y;
        if max <= px(2.) {
            return None;
        }
        let y = self.handle.offset().y;
        let (at_top, at_end) = (y > px(-1.), y < -max + px(1.));
        let fresh = self.paused_count(total).unwrap_or(0);
        let step = |id: &'static str, glyph: Glyph, says: &'static str, goes: bool, to: i8, cx: &mut Context<Shell>| {
            let at = self.clone();
            let why = if to < 0 { "Already at the first line" } else { "Already at the newest line" };
            crate::controls::probe(icon_button_if((id, key), glyph, says, goes, why), || format!("{id} {key}")).rounded_full().relative().when(goes, |d| {
                d.on_click(cx.listener(move |_, _, window, cx| {
                    let step = match to {
                        -2 => Step::First,
                        -1 => Step::PageUp,
                        1 => Step::PageDown,
                        _ => Step::Last,
                    };
                    at.step(step, window.line_height());
                    cx.notify();
                }))
            })
        };
        let newest = if fresh > 0 { "The new lines below" } else { "The newest line" };
        Some(
            div().absolute().bottom(px(12.)).right(px(22.)).child(
                scroll_steps(("log-steps", key), fresh > 0)
                    .child(step("log-start", Glyph::First, "The first line", !at_top, -2, cx))
                    .child(step("log-prev", Glyph::Up, "A page up", !at_top, -1, cx))
                    .child(step("log-next", Glyph::Down, "A page down", !at_end, 1, cx))
                    .child(step("log-end", Glyph::Last, newest, !at_end || fresh > 0, 2, cx).when(fresh > 0, |d| {
                        d.child(div().absolute().top(px(3.)).right(px(3.)).size(px(6.)).rounded_full().bg(theme::working()))
                    })),
            ),
        )
    }

    /// Takes the wheel event for this area or gives it up. Areas hear an event innermost first, and
    /// GPUI has moved this one already, so giving it up puts the area back where it stood.
    fn wheel(&self, event: &gpui::ScrollEvent, line: Pixels, sideways: bool) {
        let Some(mut w) = WHEEL.get() else { return };
        let (me, before) = (Rc::as_ptr(&self.rest) as usize, self.rest.get());
        let delta = event.delta.pixel_delta(line);
        // Only a turn mainly along the area's own way counts, so a column leaves a sideways turn
        // to the board around it and the board leaves an up-and-down one to the column.
        let (d, across, at, max) = if sideways {
            (delta.x, delta.y, before.x, self.handle.max_offset().x)
        } else {
            (delta.y, delta.x, before.y, self.handle.max_offset().y)
        };
        let can = d.abs() >= across.abs() && ((d > px(0.) && at < px(-0.5)) || (d < px(0.) && at > px(0.5) - max));
        if w.owner == 0 && can {
            w.owner = me;
        }
        if w.owner == me {
            (w.last, w.at) = (std::time::Instant::now(), event.position);
            self.rest.set(self.handle.offset());
            if !sideways {
                self.log_scrolled(-self.handle.offset().y);
            }
            WHEEL.set(Some(w));
        } else {
            self.handle.set_offset(before);
        }
    }
}

/// What a scrollbar reads: the area on screen, how far it can scroll, and how far it has.
pub struct Track {
    pub view: Bounds<Pixels>,
    pub max: Pixels,
    pub at: Pixels,
}

/// A scrollbar for any area. It draws at the right edge of the area `read`
/// names, wherever the element itself is laid out, and is not there when
/// everything fits. Dragging it calls `write` with the new distance.
pub fn scrollbar(
    read: impl Fn() -> Track + 'static,
    write: impl Fn(Pixels) + 'static,
    grab: Rc<Cell<Option<(Pixels, Pixels)>>>,
) -> impl IntoElement {
    axis_scrollbar(false, read, write, grab)
}

/// The same bar along the bottom edge of an area that scrolls sideways, as the Tasks board.
pub fn axis_scrollbar(
    sideways: bool,
    read: impl Fn() -> Track + 'static,
    write: impl Fn(Pixels) + 'static,
    grab: Rc<Cell<Option<(Pixels, Pixels)>>>,
) -> impl IntoElement {
    let write = Rc::new(write);
    // A bar's box from its place along the track and its width across it.
    let place = move |view: Bounds<Pixels>, along: Pixels, len: Pixels, across: Pixels, inset: Pixels| {
        if sideways {
            Bounds::new(point(along, view.bottom() - across - inset), size(len, across))
        } else {
            Bounds::new(point(view.right() - across - inset, along), size(across, len))
        }
    };
    let pointer = move |at: gpui::Point<Pixels>| if sideways { at.x } else { at.y };
    gpui::canvas(
        move |_, window, _| {
            let t = read();
            let h = if sideways { t.view.size.width } else { t.view.size.height };
            if t.max <= px(2.) || h < px(48.) {
                return None;
            }
            let track = h - px(4.);
            let len = (track * (h / (h + t.max))).clamp(px(28.), track - px(1.));
            let travel = track - len;
            let start = if sideways { t.view.left() } else { t.view.top() };
            let top = start + px(2.) + travel * (t.at / t.max).clamp(0., 1.);
            let over = place(t.view, top, len, px(12.), px(0.));
            // Register in paint order so an occluding panel owns the pointer.
            let hit = window.insert_hitbox(over, gpui::HitboxBehavior::BlockMouseExceptScroll).id;
            Some((t, travel, top, len, hit))
        },
        move |_, data, window, _| {
            window.on_mouse_event(|event: &gpui::ScrollEvent, phase, _, _| {
                if phase == gpui::DispatchPhase::Capture {
                    wheel_begins(event);
                }
            });
            let Some((t, travel, top, len, hit)) = data else {
                grab.set(None);
                return;
            };
            let held = grab.get().is_some();
            let hot = held || hit.is_hovered(window);
            let width = px(if hot { 7. } else { 5. });
            let thumb = place(t.view, top, len, width, px(2.));
            window.paint_quad(
                gpui::fill(
                    thumb,
                    theme::white(if held { // wash: the scrollbar thumb held, under the pointer and at rest
                        0.42
                    } else if hot {
                        0.32
                    } else {
                        0.17
                    }),
                )
                .corner_radii(width / 2.),
            );
            let (max, at) = (t.max, t.at);
            window.on_mouse_event({
                let grab = grab.clone();
                move |event: &gpui::MouseDownEvent, phase, window, cx| {
                    if phase == gpui::DispatchPhase::Bubble && event.button == gpui::MouseButton::Left && hit.is_hovered(window) {
                        grab.set(Some((pointer(event.position), at)));
                        cx.stop_propagation();
                        window.refresh();
                    }
                }
            });
            window.on_mouse_event({
                let (grab, write) = (grab.clone(), write.clone());
                move |event: &gpui::MouseMoveEvent, phase, window, cx| {
                    if phase != gpui::DispatchPhase::Capture {
                        return;
                    }
                    let Some((from, was)) = grab.get() else {
                        // Coming onto the bar or leaving it changes how it is drawn.
                        if hit.is_hovered(window) != hot {
                            window.refresh();
                        }
                        return;
                    };
                    if event.pressed_button != Some(gpui::MouseButton::Left) {
                        grab.set(None);
                    } else {
                        write((was + (pointer(event.position) - from) * (max / travel)).clamp(px(0.), max));
                        cx.stop_propagation();
                    }
                    window.refresh();
                }
            });
            window.on_mouse_event({
                let grab = grab.clone();
                move |_: &gpui::MouseUpEvent, _, window, _| {
                    if grab.take().is_some() {
                        window.refresh();
                    }
                }
            });
        },
    )
    .absolute()
    .size_0()
}

/// Gives a scrolling area its scrollbar. Call it last, after the area's
/// children, so the bar draws over them.
pub trait Scrolled {
    fn scrolled(self, at: &Scroll) -> Self;
    /// The same for an area that scrolls sideways, as the Tasks board: its bar runs along the
    /// bottom, and it takes only sideways turns, so a list inside it keeps the up-and-down ones.
    fn scrolled_sideways(self, at: &Scroll) -> Self;
}

impl Scrolled for Stateful<Div> {
    fn scrolled(self, at: &Scroll) -> Self {
        let (read, write, rest, wheel) = (at.handle.clone(), at.handle.clone(), at.rest.clone(), at.clone());
        let (drag, reveal) = (at.clone(), at.clone());
        self.track_scroll(&at.handle)
            // GPUI moves an area that scrolls one way on a turn across it too, so the board moved
            // sideways while the column under the pointer moved down.
            .restrict_scroll_to_axis()
            .on_scroll(move |event, window, _| wheel.wheel(event, window.line_height(), false))
            .on_action(move |_: &crate::controls::Reveal, window, cx| {
                if let Some(to) = crate::controls::revealing(reveal.handle.bounds(), reveal.handle.offset(), reveal.handle.max_offset()) {
                    reveal.handle.set_offset(to);
                    reveal.log_scrolled(-to.y);
                    window.refresh();
                }
                cx.propagate();
            })
            .child(scrollbar(
            move || {
                // By now the frame has pulled the area back inside its ends.
                rest.set(read.offset());
                Track { view: read.bounds(), max: read.max_offset().y, at: -read.offset().y }
            },
            move |to| {
                write.set_offset(point(write.offset().x, -to));
                drag.log_scrolled(to);
            },
            at.grab.clone(),
        ))
    }

    fn scrolled_sideways(self, at: &Scroll) -> Self {
        let wheel = at.clone();
        self.track_scroll(&at.handle)
            .restrict_scroll_to_axis()
            .on_scroll(move |event, window, _| wheel.wheel(event, window.line_height(), true))
            .child(at.sideways_bar())
    }
}

impl Scroll {
    pub fn uniform_bar(&self, list: &gpui::UniformListScrollHandle) -> impl IntoElement + use<> {
        let read = list.0.borrow().base_handle.clone();
        let write = read.clone();
        scrollbar(
            move || Track { view: read.bounds(), max: read.max_offset().y, at: -read.offset().y },
            move |to| write.set_offset(point(px(0.), -to)),
            self.grab.clone(),
        )
    }

    /// The bar along the bottom of an area that scrolls sideways. The area tracks the handle and
    /// adds this as its last child.
    pub fn sideways_bar(&self) -> impl IntoElement + use<> {
        let (read, write, rest) = (self.handle.clone(), self.handle.clone(), self.rest.clone());
        axis_scrollbar(
            true,
            move || {
                rest.set(read.offset());
                Track { view: read.bounds(), max: read.max_offset().x, at: -read.offset().x }
            },
            move |to| write.set_offset(point(-to, write.offset().y)),
            self.grab.clone(),
        )
    }

    /// A scrollbar for a list, which keeps its own place.
    pub fn list_bar<F: Fn() + 'static>(&self, list: &gpui::ListState, on_drag: F) -> impl IntoElement + use<F> {
        let (read, write) = (list.clone(), list.clone());
        scrollbar(
            move || Track {
                view: read.viewport_bounds(),
                max: read.max_offset_for_scrollbar().y,
                at: -read.scroll_px_offset_for_scrollbar().y,
            },
            move |to| {
                on_drag();
                write.set_offset_from_scrollbar(point(px(0.), -to))
            },
            self.grab.clone(),
        )
    }
}

#[cfg(test)]
mod step_tests {
    use super::*;

    /// A page keeps a tenth of the area in view, a line step is three rows, and no step leaves the log.
    #[test]
    fn a_step_stays_inside_the_log() {
        let (view, max, line) = (400., 1000., 20.);
        assert_eq!(stepped(Step::PageDown, 0., view, max, line), 360.);
        assert_eq!(stepped(Step::PageUp, 360., view, max, line), 0.);
        assert_eq!(stepped(Step::LineDown, 100., view, max, line), 160.);
        assert_eq!(stepped(Step::LineUp, 30., view, max, line), 0.);
        assert_eq!(stepped(Step::PageDown, 900., view, max, line), 1000.);
        assert_eq!((stepped(Step::First, 500., view, max, line), stepped(Step::Last, 500., view, max, line)), (0., 1000.));
        // A log that fits does not move.
        assert_eq!(stepped(Step::PageDown, 0., view, 0., line), 0.);
    }
}
