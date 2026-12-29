//! Shared interactive elements. GPUI pairs pointer and keyboard presses with
//! their releases. Only enabled actions participate in the tab order.
use gpui::{Div, ElementId, FontWeight, SharedString, Stateful, div, prelude::*, px};

use crate::theme::{self, Typeset, alpha};
use crate::glyph::{Drawn, Glyph, State};
use crate::pieces::Tipped;
use crate::ui::{Page, Shell, icon, num, tip};

/// Keep the full value with any label that can lose text. GPUI's layout contains
/// the actual ellipsis after shaping, including on a clamped final line.
pub trait ClippedLabel: ParentElement + Styled {
    #[track_caller]
    fn clipped(self, text: impl Into<SharedString>) -> Self {
        let text = text.into();
        self.clipped_as(text.clone(), text)
    }

    #[track_caller]
    fn clipped_when(self, clip: bool, text: impl Into<SharedString>) -> Self {
        if clip { self.clipped(text) } else { self.child(text.into()) }
    }

    /// `clipped_when` for text with styled runs. `full` is the text as drawn, shown on hover when cut.
    #[track_caller]
    fn clipped_styled_when(self, clip: bool, text: gpui::StyledText, full: impl Into<SharedString>) -> Self {
        if clip { self.truncate().child(label_text(text, full.into())) } else { self.child(text) }
    }

    /// A value a box chose, in a row the person decides by: a host, an address, a path. All of it
    /// is drawn, on as many lines as it needs. Cut at its end, `api.github.com.<padding>.evil.example`
    /// would read as `api.github.com.…`, and a long folder chain would hide the file's name.
    fn whole(self) -> Self {
        self.min_w_0().whitespace_normal()
    }

    #[track_caller]
    fn clipped_as(self, shown: impl Into<SharedString>, full: impl Into<SharedString>) -> Self {
        self.truncate().child(label_text(gpui::StyledText::new(shown), full.into()))
    }

    #[track_caller]
    fn clipped_path(self, path: impl Into<SharedString>) -> Self {
        let path = path.into();
        self.clipped_path_as(path.clone(), path)
    }

    /// `clipped_path` for a shortened path (`~/…`) with the whole one on hover.
    #[track_caller]
    fn clipped_path_as(self, shown: impl Into<SharedString>, full: impl Into<SharedString>) -> Self {
        self.overflow_hidden().whitespace_nowrap().text_ellipsis_start().child(label_text(gpui::StyledText::new(shown), full.into()))
    }

    #[track_caller]
    fn clamped(self, lines: usize, text: impl Into<SharedString>) -> Self {
        let text = text.into();
        self.clamped_styled(lines, gpui::StyledText::new(text.clone()), text)
    }

    #[track_caller]
    fn clamped_styled(self, lines: usize, text: gpui::StyledText, full: SharedString) -> Self {
        self.line_clamp(lines).text_ellipsis().child(label_text(text, full))
    }
}

impl<T: ParentElement + Styled> ClippedLabel for T {}

/// The parent row scopes the ID. Include the field and value so a recycled
/// row cannot keep another label's tooltip. Leave clicks to the enclosing action.
#[track_caller]
fn label_text(text: gpui::StyledText, full: SharedString) -> gpui::InteractiveText {
    use std::hash::{DefaultHasher, Hash, Hasher};
    let mut key = DefaultHasher::new();
    let at = std::panic::Location::caller();
    (at.file(), at.line(), at.column(), &*full).hash(&mut key);
    let layout = text.layout().clone();
    gpui::InteractiveText::new(ElementId::NamedInteger("label".into(), key.finish()), text)
        .tooltip(move |_, window, cx| (layout.text() != *full).then(|| tip(full.clone())(window, cx)))
}

#[track_caller]
pub fn short_id(full: &str, length: usize) -> Div {
    let short: String = full.chars().take(length).collect();
    div().flex_none().font_family(theme::MONO).type_sm().font_weight(FontWeight::NORMAL).child(label_text(gpui::StyledText::new(short), full.to_owned().into()))
}

/// Expose the same control characters as the visible text when an action
/// names a project, option or commit supplied by the checkout.
pub(crate) fn action_name(text: String) -> String {
    crate::model::marked_line(&text).map_or(text, |(marked, _)| marked)
}

/// A title at TEXT_XL: a side panel's, a dialog's, a commit's, and the first heading of reading
/// text. One style, in the display cut.
pub fn title_xl() -> Div {
    div().font_family(theme::DISPLAY).font_features(theme::features_title()).type_xl().font_weight(FontWeight::SEMIBOLD).text_color(theme::text())
}

/// A page's title, at TEXT_TITLE in the display cut.
pub fn title_page() -> Div {
    div().font_family(theme::DISPLAY).font_features(theme::features_title()).type_title().font_weight(FontWeight::SEMIBOLD).text_color(theme::text())
}

/// A row of a list. The pointer presses it and the arrows reach it; Tab does not stop on it,
/// because the list it is in is one Tab stop (`Shell::list_root`). It never holds focus itself:
/// the list does, and `ring_row` marks the row the arrows are on.
pub fn row(base: Stateful<Div>) -> Stateful<Div> {
    base.cursor_pointer().active(|s| s.bg(theme::wash_pressed()))
}

thread_local! {
    /// Whether the controls being built are Tab stops: false while a list row the arrows are
    /// not on builds its own buttons.
    static ROW_STOPS: std::cell::Cell<bool> = const { std::cell::Cell::new(true) };
}

/// While it lives, the controls `interactive` builds are, or are not, Tab stops. A list row holds
/// one while its own buttons are built: Tab reaches the buttons of the row the arrows are on
/// and of no other row, so a long list adds no stops.
pub struct RowStops(bool);

impl Drop for RowStops {
    fn drop(&mut self) {
        ROW_STOPS.set(self.0);
    }
}

pub fn row_stops(on: bool) -> RowStops {
    RowStops(ROW_STOPS.replace(on))
}

/// What `Shell::step_row` says of a list row: whether it has the focus ring, and, while this
/// lives, whether the buttons built for it are Tab stops.
pub struct RowMark {
    pub ring: bool,
    _stops: RowStops,
}

impl RowMark {
    pub fn new(ring: bool, stops: bool) -> Self {
        RowMark { ring, _stops: row_stops(stops) }
    }
}

/// The focus ring on the list row the arrows are on, as `Shell::step_row` says.
pub fn ring_row<E: Styled>(row: E, mark: &RowMark) -> E {
    if mark.ring { row.shadow(focus_ring()) } else { row }
}

pub fn action(id: impl Into<ElementId>) -> Stateful<Div> {
    action_if(id, true)
}

/// What a strip is made of: the tabs of a tab bar, the segments of a segmented control, the chips
/// of a chip row, or the options of a choice listed top to bottom.
#[derive(Clone, Copy, PartialEq, Eq, Debug)]
pub enum Strip {
    Tabs,
    Segments,
    Chips,
    Options,
}

/// One control of a strip, as this frame built it.
#[derive(Clone)]
pub struct StripMember {
    pub handle: gpui::FocusHandle,
    /// The strip it is in. Members of one strip follow each other in the order they were built.
    pub strip: usize,
    /// Whether it is the chosen one.
    pub on: bool,
    pub kind: Strip,
}

/// A segment built before its `segmented` control took it in.
const STRIP_PENDING: usize = usize::MAX;

thread_local! {
    /// Focus handles the window made for strip members to take: a control built here has no
    /// way to make one.
    static STRIP_SPARE: std::cell::RefCell<Vec<gpui::FocusHandle>> = const { std::cell::RefCell::new(Vec::new()) };
    /// Each member's handle, by its kind and id, so it keeps the keyboard from frame to frame.
    static STRIP_HANDLES: std::cell::RefCell<std::collections::HashMap<String, gpui::FocusHandle>> = std::cell::RefCell::new(std::collections::HashMap::new());
    /// The keys this frame used: a second control with the same id gets a handle of its own,
    /// and a handle no frame uses any more is dropped.
    static STRIP_USED: std::cell::RefCell<std::collections::HashSet<String>> = std::cell::RefCell::new(std::collections::HashSet::new());
    static STRIP_MEMBERS: std::cell::RefCell<Vec<StripMember>> = const { std::cell::RefCell::new(Vec::new()) };
    /// The strip being built, and how many strips this frame has started.
    static STRIP_OPEN: std::cell::Cell<Option<(usize, Strip)>> = const { std::cell::Cell::new(None) };
    static STRIP_SEQ: std::cell::Cell<usize> = const { std::cell::Cell::new(0) };
    /// Handles kept back for buttons that grant or destroy, so a frame full of new chips
    /// cannot leave one of them without a handle the app can ask about.
    static GUARD_SPARE: std::cell::RefCell<Vec<gpui::FocusHandle>> = const { std::cell::RefCell::new(Vec::new()) };
    static GUARD_HANDLES: std::cell::RefCell<std::collections::HashMap<String, gpui::FocusHandle>> = std::cell::RefCell::new(std::collections::HashMap::new());
    /// The buttons of the last frame that grant or destroy.
    static GUARDED: std::cell::RefCell<Vec<gpui::FocusHandle>> = const { std::cell::RefCell::new(Vec::new()) };
}

/// A button that grants access: Approve, Save and approve, a start that commits. The app never
/// puts the keyboard on it, and Return or Space presses it only after a person's own Tab put
/// the keyboard there and it has rested there (`Shell::press_allowed`). `key` names the button
/// among those one frame draws.
pub fn grants(base: Stateful<Div>, key: impl Into<String>) -> Stateful<Div> {
    guard(base, key.into(), None)
}

/// A button whose press cannot be taken back: the confirming button of a card that destroys
/// work, and Start, which spends money. Guarded as `grants` is.
pub fn destroys(base: Stateful<Div>, key: impl Into<String>) -> Stateful<Div> {
    guard(base, key.into(), None)
}

/// A conversation may draw more actions than the window keeps spare handles.
/// These buttons have an app context, so leave the spares for other controls.
pub fn guarded_offer(base: Stateful<Div>, key: String, cx: &mut gpui::App) -> Stateful<Div> {
    guard(base, key, Some(cx))
}

fn guard(base: Stateful<Div>, key: String, cx: Option<&mut gpui::App>) -> Stateful<Div> {
    let handle = GUARD_HANDLES.with_borrow_mut(|handles| match handles.get(&key) {
        Some(h) => Some(h.clone()),
        None => {
            let h = match cx {
                Some(cx) => cx.focus_handle(),
                None => GUARD_SPARE.with_borrow_mut(|spare| spare.pop())?,
            };
            handles.insert(key, h.clone());
            Some(h)
        }
    });
    let Some(handle) = handle else { return base };
    guard_mark(&handle);
    base.track_focus(&handle.tab_index(0).tab_stop(true))
}

/// Guards a button that already has a focus handle of the app's own.
pub fn guard_mark(handle: &gpui::FocusHandle) {
    GUARDED.with_borrow_mut(|g| g.push(handle.clone()));
}

/// The buttons the last frame drew as granting or destroying, for the tests.
pub fn guarded_all() -> Vec<gpui::FocusHandle> {
    GUARDED.with_borrow(|g| g.clone())
}

/// Whether a control is one the last frame drew as granting or destroying.
pub fn guarded(at: &gpui::FocusHandle) -> bool {
    GUARDED.with_borrow(|g| g.contains(at))
}

/// Starts a frame's strips. The window calls it before it builds anything, and gives it a way
/// to make focus handles for the members this frame adds.
pub fn strips_frame(mut make: impl FnMut() -> gpui::FocusHandle) {
    STRIP_MEMBERS.with_borrow_mut(|m| m.clear());
    let used = STRIP_USED.with_borrow_mut(std::mem::take);
    // Handles of controls the last frame did not build are let go once there are many.
    STRIP_HANDLES.with_borrow_mut(|h| {
        if h.len() > 256 {
            h.retain(|key, _| used.contains(key));
        }
    });
    STRIP_OPEN.set(None);
    STRIP_SEQ.set(0);
    STRIP_SPARE.with_borrow_mut(|spare| {
        while spare.len() < 32 {
            spare.push(make());
        }
    });
    // Handles of buttons the last frame did not draw are let go once there are many.
    let drawn = GUARDED.with_borrow_mut(std::mem::take);
    GUARD_HANDLES.with_borrow_mut(|h| {
        if h.len() > 64 {
            h.retain(|_, handle| drawn.contains(handle));
        }
    });
    GUARD_SPARE.with_borrow_mut(|spare| {
        while spare.len() < 32 {
            spare.push(make());
        }
    });
}

/// The members built from here to `strip_end`, or to the next strip, are one strip: one Tab
/// stop, with the arrows moving between them. `tab_bar` starts its own.
pub fn strip_begin(kind: Strip) {
    let seq = STRIP_SEQ.get();
    STRIP_SEQ.set(seq + 1);
    STRIP_OPEN.set(Some((seq, kind)));
}

pub fn strip_end() {
    STRIP_OPEN.set(None);
}

/// A strip built in one place: the members `build` makes are one strip, in the order it makes
/// them. `build` must make them before it returns, so an iterator is collected inside it.
pub fn strip<T>(kind: Strip, build: impl FnOnce() -> T) -> T {
    strip_begin(kind);
    let built = build();
    strip_end();
    built
}

/// Makes a control a member of the strip being built, when one of its kind is: it takes a focus
/// handle the app can ask about and move the keyboard to. A segment waits for its `segmented`.
/// With no strip of its kind open, or no handle to take, the control stays a plain Tab stop.
pub fn strip_join(base: Stateful<Div>, kind: Strip, id: &ElementId, on: bool) -> Stateful<Div> {
    let strip = match STRIP_OPEN.get() {
        Some((seq, open)) if open == kind => seq,
        _ if kind == Strip::Segments => STRIP_PENDING,
        _ => return base,
    };
    let mut key = format!("{kind:?}:{id:?}");
    let fresh = STRIP_USED.with_borrow_mut(|used| {
        let mut n = 1;
        while used.contains(&key) {
            n += 1;
            key = format!("{kind:?}:{id:?}#{n}");
        }
        used.insert(key.clone())
    });
    debug_assert!(fresh);
    let handle = STRIP_HANDLES.with_borrow_mut(|handles| match handles.get(&key) {
        Some(h) => Some(h.clone()),
        None => {
            let h = STRIP_SPARE.with_borrow_mut(|spare| spare.pop())?;
            handles.insert(key, h.clone());
            Some(h)
        }
    });
    let Some(handle) = handle else { return base };
    STRIP_MEMBERS.with_borrow_mut(|m| m.push(StripMember { handle: handle.clone(), strip, on, kind }));
    base.track_focus(&handle.tab_index(0).tab_stop(ROW_STOPS.get()))
}

/// A mark of a chart or a timeline, as a member of the strip open now (`strip(Strip::Chips, ..)`):
/// the marks of one row are one Tab stop, Left and Right move the ring, Return presses the mark,
/// and the keyboard resting on it shows `says` as the pointer's card does.
pub fn mark(base: Stateful<Div>, id: &ElementId, says: impl Into<SharedString>) -> Stateful<Div> {
    let base = strip_join(base, Strip::Chips, id, false).ringed(|s| s.shadow(focus_ring()));
    if keys_in_use() { tip_on_focus(base, says.into()) } else { base }
}

/// The strip a focused control is in, in the order its members were built, and its place there.
/// None for a control that is in no strip.
pub fn strip_of(at: &gpui::FocusHandle) -> Option<(Vec<StripMember>, usize)> {
    STRIP_MEMBERS.with_borrow(|members| {
        let me = members.iter().find(|m| m.handle == *at)?;
        if me.strip == STRIP_PENDING {
            return None;
        }
        let strip: Vec<StripMember> = members.iter().filter(|m| m.strip == me.strip).cloned().collect();
        let i = strip.iter().position(|m| m.handle == *at)?;
        Some((strip, i))
    })
}

/// The member of a strip that Tab stops at: the chosen one, or the first when none is chosen.
/// The tab bar inside a panel: its chosen tab, else its first.
pub fn tabs_in(root: &gpui::FocusHandle, window: &gpui::Window) -> Option<gpui::FocusHandle> {
    STRIP_MEMBERS.with_borrow(|members| {
        let first = members.iter().find(|m| m.kind == Strip::Tabs && root.contains(&m.handle, window))?;
        let strip: Vec<StripMember> = members.iter().filter(|m| m.strip == first.strip).cloned().collect();
        Some(strip[strip_entry(&strip)].handle.clone())
    })
}

pub fn strip_entry(strip: &[StripMember]) -> usize {
    strip.iter().position(|m| m.on).unwrap_or(0)
}

pub fn action_if(id: impl Into<ElementId>, enabled: bool) -> Stateful<Div> {
    div().id(id).when(enabled, interactive)
}

/// A quiet link inside a passing status line, such as "Show the logs" beside a startup step: muted
/// text with a dashed underline, no frame or fill, brighter on hover, in the text of a button of
/// `size`. GPUI draws no dashed text underline, so a dashed bottom border stands in for it.
pub fn quiet_link(id: impl Into<ElementId>, label: impl Into<SharedString>, size: ButtonSize) -> Stateful<Div> {
    size.typeset(action(id))
        .group("quiet-link")
        .flex()
        .flex_none()
        .items_center()
        .rounded(px(theme::RADIUS_2))
        .text_color(theme::muted())
        .hover(|s| s.text_color(theme::text()))
        .child(
            div()
                .border_b_1()
                .border_dashed()
                .border_color(theme::border_outline())
                .group_hover("quiet-link", |s| s.border_color(theme::muted()))
                .child(label.into()),
        )
}

/// A small remove button inside a row or chip: the mouse reaches it, Tab skips it, so
/// Tab goes from field to field instead of stopping on every ×.
pub fn remover(id: impl Into<ElementId>) -> Stateful<Div> {
    div().id(id).cursor_pointer().active(|s| s.bg(theme::wash_pressed()))
}

pub fn interactive(base: Stateful<Div>) -> Stateful<Div> {
    // Where the control was drawn last, for `Reveal`: GPUI keeps the control's focus handle to
    // itself, so the control answers for itself when it is the one focused.
    let note = std::rc::Rc::new(std::cell::Cell::new(None::<gpui::Bounds<gpui::Pixels>>));
    let noted = note.clone();
    // A focus border would move the content and replace the selected tab's underline. Pressed is a
    // stronger wash, never an opacity: the amber and danger buttons set their own darker fill.
    base.tab_index(0)
        // A control of its own in the key path, so a row's tooltip is not shown for a button in it.
        // The buttons of a list row the arrows are not on take a click, and no Tab.
        .tab_stop(ROW_STOPS.get())
        .cursor_pointer()
        .ringed(|s| s.shadow(focus_ring()))
        .active(|s| s.bg(theme::wash_pressed()))
        .on_action(move |_: &Reveal, _, cx| {
            // The focused control answers first; a row around it must not take its place.
            if REVEALING.get().is_none() {
                REVEALING.set(noted.get());
            }
            cx.propagate();
        })
        .child(gpui::canvas(move |bounds, _, _| note.set(Some(bounds)), |_, _, _, _| {}).absolute().inset_0())
}

gpui::actions!(coop_gui, [Reveal]);

thread_local! {
    /// Where the control the keyboard just moved to is drawn, while `Reveal` goes from it out
    /// through the scrolling areas around it. Each area moves it by as far as it scrolled.
    static REVEALING: std::cell::Cell<Option<gpui::Bounds<gpui::Pixels>>> = const { std::cell::Cell::new(None) };
}

/// After Tab or Shift-Tab moved the focus: each scrolling area around the focused control scrolls
/// just far enough to show it whole, once. Nothing repeats it, so the wheel can move the area away
/// again, and a click, which never calls it, never scrolls.
pub fn reveal_focused(window: &mut gpui::Window, cx: &mut gpui::App) {
    REVEALING.set(None);
    window.dispatch_action(Box::new(Reveal), cx);
}

/// For a scrolling area that `Reveal` passes through, showing `view` at `from` with `max` to go:
/// the offset that shows the focused control, or None when it shows already or no control is
/// being revealed.
pub fn revealing(
    view: gpui::Bounds<gpui::Pixels>,
    from: gpui::Point<gpui::Pixels>,
    max: gpui::Point<gpui::Pixels>,
) -> Option<gpui::Point<gpui::Pixels>> {
    let item = REVEALING.get()?;
    let to = reveal_offset(item, view, from, max);
    // The area around this one shows the control where this one moved it.
    REVEALING.set(Some(gpui::Bounds { origin: item.origin + (to - from), size: item.size }));
    (to != from).then_some(to)
}

/// A list GPUI scrolls itself (`uniform_list`, `list`) shows the control Tab lands on whole, as
/// `Scrolled::scrolled` does for a scrolling Div. Call it on the list's own element or on the
/// element that holds the list and its bar: `Reveal` reaches it on its way out from the row.
pub trait Reveals: InteractiveElement + Sized {
    fn reveals_uniform(self, list: &gpui::UniformListScrollHandle) -> Self {
        let handle = list.0.borrow().base_handle.clone();
        self.on_action(move |_: &Reveal, window, cx| {
            if let Some(to) = revealing(handle.bounds(), handle.offset(), handle.max_offset()) {
                handle.set_offset(to);
                window.refresh();
            }
            cx.propagate();
        })
    }

    fn reveals_list(self, list: &gpui::ListState) -> Self {
        let list = list.clone();
        self.on_action(move |_: &Reveal, window, cx| {
            let from = list.scroll_px_offset_for_scrollbar();
            if let Some(to) = revealing(list.viewport_bounds(), from, list.max_offset_for_scrollbar()) {
                // A list keeps its place as a row and a distance into it: move it by the difference.
                list.scroll_by(from.y - to.y);
                window.refresh();
            }
            cx.propagate();
        })
    }
}

impl<T: InteractiveElement> Reveals for T {}

/// The offset of an area showing `view` at `offset`, with `max` to go each way, that moves least
/// to show `item` (drawn at `offset`) whole; its start when the item is larger than the view.
pub fn reveal_offset(
    item: gpui::Bounds<gpui::Pixels>,
    view: gpui::Bounds<gpui::Pixels>,
    offset: gpui::Point<gpui::Pixels>,
    max: gpui::Point<gpui::Pixels>,
) -> gpui::Point<gpui::Pixels> {
    let axis = |start: f32, end: f32, view_start: f32, view_end: f32, at: f32, max: f32| {
        let shift = if start < view_start || end - start > view_end - view_start {
            view_start - start
        } else if end > view_end {
            view_end - end
        } else {
            0.
        };
        (at + shift).clamp(-max.max(0.), 0.)
    };
    gpui::point(
        px(axis(item.left().into(), item.right().into(), view.left().into(), view.right().into(), offset.x.into(), max.x.into())),
        px(axis(item.top().into(), item.bottom().into(), view.top().into(), view.bottom().into(), offset.y.into(), max.y.into())),
    )
}

thread_local! {
    /// Whether the keyboard is in use: a key-down sets it, a mouse press or the wheel clears it.
    static KEYS: std::cell::Cell<bool> = const { std::cell::Cell::new(false) };
}

/// Whether the person is using the keyboard now. The focus ring is drawn only then.
pub fn keys_in_use() -> bool {
    KEYS.get()
}

/// Records that the keyboard is, or no longer is, in use, and draws the windows again when that changed.
pub fn set_keys(on: bool, cx: &mut gpui::App) {
    if KEYS.replace(on) != on {
        cx.refresh_windows();
    }
}

/// Every key-down, whatever has the keyboard, says the keyboard is in use.
pub fn watch_keys(cx: &mut gpui::App) -> gpui::Subscription {
    cx.intercept_keystrokes(|_, _, cx| set_keys(true, cx))
}

/// The look of the one control that has the keyboard, drawn only while the keyboard is in use.
/// GPUI's own `focus_visible` is cleared by a mouse move, which hid the ring from a person who
/// only brushed the trackpad, so the app keeps the flag itself.
pub trait Ringed: InteractiveElement {
    fn ringed(self, look: impl FnOnce(gpui::StyleRefinement) -> gpui::StyleRefinement) -> Self {
        if keys_in_use() { self.focus(look) } else { self }
    }
}

impl<E: InteractiveElement> Ringed for E {}

/// The keyboard focus mark of every control and field: a 2px cyan ring at the inside edge and
/// a 1px `bg` line inside it. Cyan alone vanishes on amber and danger fills; the dark line
/// keeps it apart from them and cannot be seen on a neutral one. Inset, so nothing moves.
pub fn focus_ring() -> Vec<gpui::BoxShadow> {
    // Painted in order: the dark line first, the ring over its outer part.
    vec![
        gpui::BoxShadow::new(px(0.), px(0.), theme::bg()).spread_radius(px(3.)).inset(),
        gpui::BoxShadow::new(px(0.), px(0.), theme::cyan()).spread_radius(px(2.)).inset(),
    ]
}

thread_local! {
    /// Where each element `placed` marks was drawn, by its key, and the frame it was drawn in.
    /// `next_frame` lets go of the places the last frame did not draw, so scrolling a long
    /// list does not keep one for every row it ever drew.
    static PLACES: std::cell::RefCell<std::collections::HashMap<SharedString, (gpui::Bounds<gpui::Pixels>, u64)>> = Default::default();
}

/// Whether the window self-test runs. Only then does `probe` note a place.
static PROBING: std::sync::atomic::AtomicBool = std::sync::atomic::AtomicBool::new(false);

/// Set once by `--selftest`, before the window opens.
pub fn set_probing(on: bool) {
    PROBING.store(on, std::sync::atomic::Ordering::Relaxed);
}

/// `placed` for a key only the window self-test reads. On any other run it returns `base` as it
/// is and never builds the key: a row's key costs nothing on every frame.
pub fn probe<E: ParentElement + Styled, K: Into<SharedString>>(base: E, key: impl FnOnce() -> K) -> E {
    if !PROBING.load(std::sync::atomic::Ordering::Relaxed) {
        return base;
    }
    placed(base, key())
}

/// Notes where `base` is drawn under `key`, so the window shows a disabled control's reason
/// under it, and the window self-test presses a control where the layout put it.
pub fn placed<E: ParentElement + Styled>(base: E, key: impl Into<SharedString>) -> E {
    let key = key.into();
    let note = move |bounds, _: &mut gpui::Window, _: &mut gpui::App| {
        let frame = FRAME.with(|f| f.get());
        PLACES.with_borrow_mut(|m| m.insert(key, (bounds, frame)))
    };
    // Not `.relative()`: that would undo a caller's `.absolute()`, and Taffy places an absolute
    // child in its parent's box whatever the parent's position.
    base.child(gpui::canvas(note, |_, _, _, _| {}).absolute().inset_0())
}

/// How long a menu, a popover, the toast or a confirmation takes to open.
pub const OPEN_QUICK: f32 = 0.16;
/// How long a side panel or the drawer takes to slide in.
pub const OPEN_PANEL: f32 = 0.20;
/// How long a tooltip takes to fade in: short, as it follows the pointer.
pub const OPEN_TIP: f32 = 0.10;
/// How long a bar's fill takes to reach a new value.
pub const MOVE: f32 = 0.28;

/// A value on its way from where it was drawn to where it is going.
struct Tween {
    from: f32,
    to: f32,
    since: std::time::Instant,
    frame: u64,
}

impl Tween {
    fn at(&self, now: std::time::Instant, secs: f32) -> f32 {
        self.from + (self.to - self.from) * eased_open((now - self.since).as_secs_f32() / secs)
    }
}

thread_local! {
    /// The window's frame count, which `opening` reads to tell a first frame from a later one.
    static FRAME: std::cell::Cell<u64> = const { std::cell::Cell::new(0) };
    /// When each opening element was first drawn, and the frame it was drawn last, by its key.
    static OPENED: std::cell::RefCell<std::collections::HashMap<u64, (std::time::Instant, u64)>> = Default::default();
    /// Whether an element drawn this frame is still opening, so one more frame is needed.
    static OPENING: std::cell::Cell<bool> = const { std::cell::Cell::new(false) };
    /// Each moving value by its key (`eased`).
    static EASED: std::cell::RefCell<std::collections::HashMap<u64, Tween>> = Default::default();
}

/// Counts one frame of the window: called once at the top of each render.
pub fn next_frame() {
    let frame = FRAME.with(|f| {
        f.set(f.get() + 1);
        f.get()
    });
    PLACES.with_borrow_mut(|m| m.retain(|_, (_, drawn)| *drawn + 1 >= frame));
    // A value not drawn for a while starts at its place when it is drawn again, so it is dropped.
    if frame % 512 == 0 {
        EASED.with_borrow_mut(|m| m.retain(|_, t| t.frame + 512 >= frame));
    }
}

/// The window's frame count: an element drawn again after a frame without it is new.
pub fn frame() -> u64 {
    FRAME.with(|f| f.get())
}

/// How far an element is through opening, 0 to 1 and eased out, `secs` after the first frame it
/// was drawn in. It opens again only when a frame went by without it. Held still (Reduce Motion,
/// or a window that is not active, such as a screenshot's) it is open from the first frame.
pub fn opening(key: impl std::hash::Hash, secs: f32) -> f32 {
    use std::hash::Hasher;
    let mut hasher = std::collections::hash_map::DefaultHasher::new();
    key.hash(&mut hasher);
    let (now, frame) = (std::time::Instant::now(), FRAME.with(|f| f.get()));
    if crate::charts::still() {
        // Still counted as drawn, and as long open: an element shown while the window was behind
        // another app must not open again when the window comes back.
        let long_ago = now.checked_sub(std::time::Duration::from_secs_f32(secs)).unwrap_or(now);
        OPENED.with_borrow_mut(|m| m.insert(hasher.finish(), (long_ago, frame)));
        return 1.;
    }
    let since = OPENED.with_borrow_mut(|m| {
        let at = m.entry(hasher.finish()).or_insert((now, frame));
        if at.1 + 1 < frame {
            at.0 = now;
        }
        at.1 = frame;
        now - at.0
    });
    let t = eased_open(since.as_secs_f32() / secs);
    if t < 1. {
        OPENING.with(|o| o.set(true));
    }
    t
}

/// `target`, reached over `secs` from the value drawn before, eased out: a bar's fill moves to a
/// new value and does not jump. It is at `target` at once when it is first drawn, when a frame
/// went by without it (a row scrolled back into view), and when held still. The element that
/// draws it carries `opening_frames`.
pub fn eased(key: impl std::hash::Hash, target: f32, secs: f32) -> f32 {
    use std::hash::Hasher;
    if crate::charts::still() {
        return target;
    }
    let mut hasher = std::collections::hash_map::DefaultHasher::new();
    key.hash(&mut hasher);
    let (now, frame) = (std::time::Instant::now(), FRAME.with(|f| f.get()));
    let (value, moving) = EASED.with_borrow_mut(|m| {
        let tween = m.entry(hasher.finish()).or_insert(Tween { from: target, to: target, since: now, frame });
        if tween.frame + 1 < frame {
            *tween = Tween { from: target, to: target, since: now, frame };
        } else if tween.to != target {
            *tween = Tween { from: tween.at(now, secs), to: target, since: now, frame };
        }
        tween.frame = frame;
        (tween.at(now, secs), (now - tween.since).as_secs_f32() < secs && tween.from != tween.to)
    });
    if moving {
        OPENING.with(|o| o.set(true));
    }
    value
}

/// Ease out: fast at first, settling at the end.
pub fn eased_open(t: f32) -> f32 {
    let t = t.clamp(0., 1.);
    1. - (1. - t).powi(3)
}

/// Asks for one more frame while an element drawn in this one is still opening. Each opening
/// element carries it, as a frame requested while drawing is otherwise dropped.
pub fn opening_frames() -> gpui::Canvas<()> {
    gpui::canvas(
        |_, window, _| {
            if OPENING.with(|o| o.replace(false)) {
                window.request_animation_frame();
            }
        },
        |_, _, _, _| {},
    )
}

/// Where the element `placed` under `key` was drawn since the last call, if it was.
pub fn take_place(key: &str) -> Option<gpui::Bounds<gpui::Pixels>> {
    PLACES.with_borrow_mut(|m| m.remove(key)).map(|(bounds, _)| bounds)
}

/// `take_place` for every key that starts with `prefix`, such as each drawn line of a list: the
/// rest of each key and where it was drawn.
pub fn take_places(prefix: &str) -> Vec<(String, gpui::Bounds<gpui::Pixels>)> {
    PLACES.with_borrow_mut(|m| {
        let keys: Vec<_> = m.keys().filter(|k| k.starts_with(prefix)).cloned().collect();
        keys.into_iter().filter_map(|k| m.remove(&k).map(|(bounds, _)| (k[prefix.len()..].to_string(), bounds))).collect()
    })
}

/// A Small (24) icon button's frame for a glyph the caller adds, at full strength: for a row's
/// own buttons, which color their glyph or use `IconSize::quiet`.
pub fn small_icon_button(id: impl Into<ElementId>) -> Stateful<Div> {
    IconSize::SMALL.frame(action(id)).hover(|s| s.bg(theme::wash_control_hover()))
}

/// A tab's close mark: 20 points to see, 24 to press. A Tab stop, since stopping an agent
/// from its tab has no other key.
/// A tab's ×. `armed` after a first press that a second must confirm: the mark turns red.
pub fn tab_close(id: impl Into<ElementId>, armed: bool) -> Stateful<Div> {
    // Armed, the next press stops the agent: the mark turns from close to stop.
    let (glyph, mark) = if armed { (Glyph::Stop.at(State::Armed), theme::danger()) } else { (Glyph::Close.into(), theme::muted()) };
    interactive(remove_button(id, theme::HEIGHT_INLINE)).when(armed, |d| d.bg(theme::tint_bg(theme::danger()))).child(icon(glyph, theme::ICON_XS, mark))
}

/// The one × that takes an item off a list (a label, a release, a subtask, a file): a 16-point
/// mark in a 24-point target, a Tab stop.
pub fn remove_x(id: impl Into<ElementId>) -> Stateful<Div> {
    interactive(remove_button(id, 16.)).child(icon(Glyph::Close, theme::ICON_XS, theme::muted()))
}

/// A small remove mark (a chip's ×, a row's ×) for the caller's glyph: `mark` points to see, in a
/// 24-point press target that takes no more room than the mark, so nothing around it moves.
pub fn remove_button(id: impl Into<ElementId>, mark: f32) -> Stateful<Div> {
    remove_button_on(id, mark, None)
}

/// A remove mark with a fill of its own, for one that sits over a picture.
pub fn remove_button_on(id: impl Into<ElementId>, mark: f32, fill: Option<gpui::Hsla>) -> Stateful<Div> {
    let inset = (theme::HEIGHT_SMALL - mark) / 2.;
    let radius = if mark >= theme::HEIGHT_INLINE { theme::RADIUS_6 } else { theme::RADIUS_4 };
    remover(id)
        .group("remove")
        .relative()
        .size(px(theme::HEIGHT_SMALL))
        // Concentric with the mark, so the shared focus ring follows its round corners.
        .rounded(px(radius + inset))
        .m(px(-inset))
        .flex()
        .flex_none()
        .items_center()
        .justify_center()
        // The mark's fill, under the glyph the caller adds.
        .child(
            div()
                .absolute()
                .top(px(inset))
                .left(px(inset))
                .size(px(mark))
                .rounded(px(radius))
                .when_some(fill, |d, fill| d.bg(fill))
                .group_hover("remove", |s| s.bg(theme::wash_pressed())),
        )
}

/// How big an icon-only button is: Inline 20 inside a line of text (with 24 points of room
/// around it), Small 24 in a row or a dense toolbar, Regular 28 in a toolbar or a heading.
#[derive(Clone, Copy)]
pub struct IconSize {
    pub size: f32,
    pub radius: f32,
    pub glyph: f32,
}

impl IconSize {
    pub const INLINE: IconSize = IconSize { size: theme::HEIGHT_INLINE, radius: theme::RADIUS_6, glyph: theme::ICON_SM };
    pub const SMALL: IconSize = IconSize { size: theme::HEIGHT_SMALL, radius: theme::RADIUS_6, glyph: theme::ICON_SM };
    pub const REGULAR: IconSize = IconSize { size: theme::HEIGHT_REGULAR, radius: theme::RADIUS_8, glyph: theme::ICON_MD };

    fn frame(self, base: Stateful<Div>) -> Stateful<Div> {
        base.size(px(self.size)).flex_none().flex().items_center().justify_center().rounded(px(self.radius))
    }

    pub fn button(self, id: impl Into<ElementId>, glyph: impl Into<Drawn>, label: impl Into<SharedString>) -> Stateful<Div> {
        self.button_if(id, glyph, label, true, "")
    }

    /// An icon button whose glyph has a color of its own: it points at something that waits.
    pub fn button_tinted(self, id: impl Into<ElementId>, glyph: impl Into<Drawn>, label: impl Into<SharedString>, color: gpui::Hsla) -> Stateful<Div> {
        self.frame(action_if(id, true)).hover(|s| s.bg(theme::wash_control_hover())).tipped(label).child(icon(glyph.into(), self.glyph, color))
    }

    /// An icon button that may not be pressable now: then it shows `why` in place of its label.
    pub fn button_if(
        self,
        id: impl Into<ElementId>,
        glyph: impl Into<Drawn>,
        label: impl Into<SharedString>,
        enabled: bool,
        why: impl Into<SharedString>,
    ) -> Stateful<Div> {
        let glyph = glyph.into();
        let base = self.frame(action_if(id, enabled));
        if enabled {
            base.hover(|s| s.bg(theme::wash_control_hover())).tipped(label).child(icon(glyph, self.glyph, theme::muted()))
        } else {
            disabled(base, why).child(icon(glyph, self.glyph, theme::text_disabled()))
        }
    }

    /// A row's quiet button: its glyph is muted until the pointer is on the row named `group`
    /// (and so on the button too), then it takes the text color. Always drawn, never faded.
    pub fn quiet(self, id: impl Into<ElementId>, glyph: impl Into<Drawn>, label: impl Into<SharedString>, group: &'static str) -> Stateful<Div> {
        self.frame(action(id))
            .hover(|s| s.bg(theme::wash_control_hover()))
            .tipped(label)
            .child(quiet_glyph(icon(glyph, self.glyph, theme::muted()), group))
    }
}

/// A muted glyph that takes the text color while the row named `group` is under the pointer.
pub fn quiet_glyph(glyph: gpui::Svg, group: &'static str) -> gpui::Svg {
    glyph.group_hover(group, |s| s.text_color(theme::text()))
}

pub fn icon_button(id: impl Into<ElementId>, glyph: impl Into<Drawn>, label: impl Into<SharedString>) -> Stateful<Div> {
    IconSize::REGULAR.button(id, glyph, label)
}

pub fn icon_button_if(
    id: impl Into<ElementId>,
    glyph: impl Into<Drawn>,
    label: impl Into<SharedString>,
    enabled: bool,
    why: impl Into<SharedString>,
) -> Stateful<Div> {
    IconSize::REGULAR.button_if(id, glyph, label, enabled, why)
}

/// An arrow that scrolls a conversation. With nowhere to go it stays in its place, dim, and says
/// why, so quick presses land on the same arrow.
pub fn scroll_step(id: &'static str, glyph: Glyph, says: &'static str, goes: bool) -> Stateful<Div> {
    let why = match glyph {
        Glyph::First => "Already at the start of the conversation",
        Glyph::Up => "No earlier message of yours",
        _ => "Already at the newest message",
    };
    icon_button_if(id, glyph, says, goes, why).rounded_full()
}

/// How long the pointer rests on a control that cannot be pressed before it says why: shorter
/// than a label's tooltip, as the reason is what the person came for.
pub const WHY_DELAY: std::time::Duration = std::time::Duration::from_millis(120);

/// The one look of a control that cannot be pressed now: no fill, the disabled text color, and
/// the reason on hover. A control with a frame keeps it, in `theme::ring()`. Never an opacity.
/// Tab stops on it too, and the window shows the reason beside it then (`focused_why`): a
/// tooltip opens only under the pointer.
pub fn disabled(base: Stateful<Div>, why: impl Into<SharedString>) -> Stateful<Div> {
    reasoned(base, why, true)
}

/// `disabled`, with or without the Tab stop: a menu's rows that cannot be chosen are skipped
/// by Tab, as a Mac menu skips them.
fn reasoned(base: Stateful<Div>, why: impl Into<SharedString>, stop: bool) -> Stateful<Div> {
    let why = why.into();
    let base = base
        .when(stop, |d| d.tab_index(0).ringed(|s| s.shadow(focus_ring())))
        .text_color(theme::text_disabled())
        .tooltip(tip(why.clone()))
        .tooltip_show_delay(WHY_DELAY);
    shown_on_focus(base, "Disabled", None, why)
}

/// Names a control's tooltip and where the control is drawn, for `focused_tip`.
pub fn tip_on_focus(base: Stateful<Div>, says: SharedString) -> Stateful<Div> {
    shown_on_focus(base, "Tip", None, says)
}

/// `tip_on_focus` for a control that has a key context name of its own: a control holds one key
/// context, so the name goes into the same one.
pub fn tip_on_focus_in(base: Stateful<Div>, name: &'static str, says: SharedString) -> Stateful<Div> {
    shown_on_focus(base, "Tip", Some(name), says)
}

/// The tooltip of the control the keyboard is on, and where the control was drawn. The window
/// shows it once the keyboard has rested there as long as the pointer rests for a tooltip.
pub fn focused_tip(window: &gpui::Window) -> Option<(SharedString, gpui::Bounds<gpui::Pixels>)> {
    if !window.last_input_was_keyboard() {
        return None;
    }
    let stack = window.context_stack();
    let context = stack.last().filter(|c| c.contains("Tip"))?;
    let at = PLACES.with_borrow(|m| m.get(context.get("place")?.as_ref()).map(|(bounds, _)| *bounds))?;
    Some((context.get("why")?.clone(), at))
}

/// The bar Left (`by` -1) or Right (1) goes to among `filled`, in order, from the one at `at`.
/// With none chosen Left starts at the last and Right at the first. From one that is no longer
/// filled, as when the hour turns, it goes to the nearest that way. The ends stay where they are.
pub fn bar_step(filled: &[usize], at: Option<usize>, by: isize) -> Option<usize> {
    match at.and_then(|at| filled.iter().position(|ix| *ix == at)) {
        Some(ix) => filled.get((ix as isize + by).clamp(0, filled.len() as isize - 1) as usize).copied(),
        None if by < 0 => filled.iter().rev().find(|ix| at.is_none_or(|at| **ix < at)).or(filled.first()).copied(),
        None => filled.iter().find(|ix| at.is_none_or(|at| **ix > at)).or(filled.last()).copied(),
    }
}

/// The card of the bar the keyboard is on: the pointer's tooltip text, under the bar.
pub fn bar_card(says: impl Into<SharedString>) -> Div {
    let card = gpui::anchored().snap_to_window().child(probe(crate::pieces::tip_frame().whitespace_nowrap().child(says.into()), || "keyed bar"));
    div().absolute().left_0().top_full().mt(px(theme::SPACE_4)).child(gpui::deferred(card).with_priority(11))
}

/// How long the keyboard rests on a control before its tooltip shows.
pub const FOCUS_TIP_DELAY: f64 = 0.6;

/// Names `says` and where `base` is drawn in its key context, for `focused_why`.
fn shown_on_focus(mut base: Stateful<Div>, kind: &'static str, name: Option<&'static str>, says: SharedString) -> Stateful<Div> {
    let place = format!("{}\t{says}", base.interactivity().element_id.as_ref().map(|id| id.to_string()).unwrap_or_default());
    let mut context = gpui::KeyContext::default();
    context.add(kind);
    if let Some(name) = name {
        context.add(name);
    }
    context.set("why", says);
    context.set("place", place.clone());
    placed(base.key_context(context), place)
}

thread_local! {
    /// What the list row the arrows are on says, and the key of where it was drawn.
    static ROW_TIP: std::cell::RefCell<Option<(SharedString, SharedString)>> = const { std::cell::RefCell::new(None) };
}

/// `ring_row` for a row with more to say than it shows: its full title, the exact time behind an
/// "ago" label, or the lines of its hover card. The window shows `says` under the row once the
/// keyboard has rested on it, as the pointer's tooltip does. Lines of text draw as a card.
pub fn ring_row_says<E: ParentElement + Styled>(row: E, mark: &RowMark, key: impl Into<SharedString>, says: impl FnOnce() -> String) -> E {
    if !mark.ring {
        return row;
    }
    let key = key.into();
    ROW_TIP.with_borrow_mut(|tip| *tip = Some((says().into(), key.clone())));
    placed(row.shadow(focus_ring()), key)
}

thread_local! {
    /// The page's list when it has no row for the arrows and the keyboard is in use.
    static ROWLESS: std::cell::RefCell<Option<gpui::FocusHandle>> = const { std::cell::RefCell::new(None) };
}

/// Names the page's list as one with no rows, or as one that has them again.
pub fn rowless_list(handle: Option<gpui::FocusHandle>) {
    ROWLESS.with_borrow_mut(|at| *at = handle);
}

/// The keyboard's mark for an empty list, for the element that says the list is empty: a thin
/// rounded frame just inside it, painted only while that list has the keyboard.
pub fn rowless_mark() -> Option<impl IntoElement> {
    let handle = ROWLESS.with_borrow(|at| at.clone())?;
    let frame = move |bounds: gpui::Bounds<gpui::Pixels>, _: (), window: &mut gpui::Window, _: &mut gpui::App| {
        if handle.is_focused(window) {
            let at = bounds.inset(px(theme::SPACE_6));
            window.paint_quad(gpui::quad(at, px(theme::RADIUS_8), gpui::transparent_black(), px(1.5), theme::cyan(), gpui::BorderStyle::default()));
        }
    };
    Some(gpui::canvas(|_, _, _| {}, frame).absolute().top_0().left_0().size_full())
}

/// Replaces what the ring row says with a part of it the keyboard stepped to, drawn at `key`
/// (a `placed` element): a timeline bar's stage, wait or state.
pub fn row_part_says(says: impl Into<SharedString>, key: impl Into<SharedString>) {
    ROW_TIP.with_borrow_mut(|tip| *tip = Some((says.into(), key.into())));
}

/// What the row the arrows are on says and where it is, while its list has the keyboard.
pub fn row_tip(window: &gpui::Window) -> Option<(SharedString, gpui::Bounds<gpui::Pixels>)> {
    if !window.last_input_was_keyboard() {
        return None;
    }
    window.context_stack().last().filter(|c| c.contains("List"))?;
    let (says, key) = ROW_TIP.with_borrow(|tip| tip.clone())?;
    let at = PLACES.with_borrow(|m| m.get(&key).map(|(bounds, _)| *bounds))?;
    Some((says, at))
}

/// Hover cards for the keyboard.
pub trait Carded {
    /// A control whose hover card shows while the keyboard is on it: `lines` are the card's.
    fn detailed(self, lines: impl Into<SharedString>) -> Self;
    /// A label with a hover card becomes a Tab stop, so its card can be read without the pointer.
    fn carded(self, lines: impl Into<SharedString>) -> Self;
}

impl Carded for Stateful<Div> {
    fn detailed(self, lines: impl Into<SharedString>) -> Self {
        if keys_in_use() { shown_on_focus(self, "Detail", None, lines.into()) } else { self }
    }

    fn carded(self, lines: impl Into<SharedString>) -> Self {
        self.tab_index(0).ringed(|s| s.shadow(focus_ring())).detailed(lines)
    }
}

/// The reason of the control that cannot be pressed and has the keyboard, or the detail of a
/// `detailed` one, and where it was drawn: shown only while the keyboard moved the focus there.
pub fn focused_why(window: &gpui::Window) -> Option<(SharedString, gpui::Bounds<gpui::Pixels>)> {
    if !window.last_input_was_keyboard() {
        return None;
    }
    let stack = window.context_stack();
    let context = stack.last().filter(|c| c.contains("Disabled") || c.contains("Detail"))?;
    let at = PLACES.with_borrow(|m| m.get(context.get("place")?.as_ref()).map(|(bounds, _)| *bounds))?;
    Some((context.get("why")?.clone(), at))
}

/// Shared floating navigation for conversations and terminal output.
pub fn scroll_steps(id: impl Into<ElementId>, fresh: bool) -> Stateful<Div> {
    div()
        .id(id)
        .p(px(theme::SPACE_2))
        .flex()
        .items_center()
        .gap(px(theme::SPACE_1))
        .rounded_full()
        // Quiet at rest by its fill and frame, never by an opacity.
        .bg(if fresh { theme::raised() } else { theme::surface() })
        .border_1()
        .border_color(if fresh { theme::border_float() } else { theme::ring() })
        .hover(|s| s.bg(theme::raised()).border_color(theme::border_float()))
        .occlude()
}

pub fn tab_bar() -> Div {
    // The tabs added to it are one strip.
    strip_begin(Strip::Tabs);
    div().flex_none().flex().flex_wrap().items_center().gap_x(px(theme::SPACE_4)).border_b_1().border_color(theme::rule())
}

fn tab_frame(base: Stateful<Div>, on: bool) -> Stateful<Div> {
    base.flex_none()
        .whitespace_nowrap()
        .h(px(theme::ROW_TAB))
        .px(px(theme::SPACE_12))
        .flex()
        .items_center()
        .gap(px(theme::SPACE_6))
        .type_md()
        .font_weight(FontWeight::MEDIUM)
        .border_b_2()
        .border_color(if on { theme::amber() } else { gpui::transparent_black() })
}

/// A tab of a `tab_bar` for the caller's label; `tab` adds the label, count and mark itself.
pub fn tab_button(id: impl Into<ElementId>, on: bool) -> Stateful<Div> {
    let id = id.into();
    strip_join(tab_frame(action(id.clone()), on), Strip::Tabs, &id, on).text_color(if on { theme::text() } else { theme::muted() }).hover(|s| s.text_color(theme::text()))
}

/// What a tab carries after its name and count: a shape for each state, the status icons'
/// meanings, so the states differ without their colors. Each mark also says what it means when
/// the pointer is on the tab.
pub enum Mark {
    None,
    /// Work going on, as its glyph's motion (`charts::working`).
    Busy(Glyph, &'static str),
    /// Passed, as a check.
    Passed(&'static str),
    /// Something to look at that has not failed, as a warning sign.
    Warn(&'static str),
    /// Failed, as an x.
    Failed(&'static str),
}

/// A tab: its name, then its count in the shared count style, then its mark.
pub fn tab(id: impl Into<ElementId>, label: impl Into<SharedString>, count: Option<String>, mark: Mark, on: bool) -> Stateful<Div> {
    tab_if(id, label, count, mark, on, true, "")
}

/// A tab that may not open now: then it shows `why` on hover and takes no hover color.
pub fn tab_if(
    id: impl Into<ElementId>,
    label: impl Into<SharedString>,
    count: Option<String>,
    mark: Mark,
    on: bool,
    enabled: bool,
    why: impl Into<SharedString>,
) -> Stateful<Div> {
    let base = if enabled { tab_button(id, on) } else { disabled(tab_frame(action_if(id, false), on), why) };
    let says = match mark {
        Mark::None => None,
        Mark::Busy(_, says) | Mark::Passed(says) | Mark::Warn(says) | Mark::Failed(says) => Some(says),
    };
    base.child(label.into())
        .when_some(count, |d, n| d.child(crate::ui::count_num(n)))
        .map(|d| match mark {
            Mark::None => d,
            Mark::Busy(work, _) => d.child(crate::charts::working(work, theme::ICON_XS, theme::working())),
            Mark::Passed(_) => d.child(icon(Glyph::Passed, theme::ICON_XS, theme::success())),
            Mark::Warn(_) => d.child(icon(Glyph::Warning, theme::ICON_XS, theme::warning())),
            Mark::Failed(_) => d.child(icon(Glyph::Failed, theme::ICON_XS, theme::danger())),
        })
        .when_some(says.filter(|_| enabled), |d, says| d.tipped(says))
}

pub fn search_field(clear: &'static str, field: &gpui::Entity<crate::input::TextInput>, cx: &mut gpui::Context<crate::ui::Shell>) -> Div {
    let input = field.clone();
    div()
        .h(px(theme::HEIGHT_REGULAR))
        .px(px(theme::SPACE_8))
        .flex()
        .flex_none()
        .items_center()
        .gap(px(theme::SPACE_6))
        .rounded(px(theme::RADIUS_8))
        .bg(theme::wash_hover())
        .border_1()
        .map(|d| crate::input::framed(d, field, theme::ring()))
        .child(icon(Glyph::Search, theme::ICON_SM, theme::muted()))
        .child(div().flex_1().min_w_0().child(field.clone()))
        .when(!field.read(cx).content.is_empty(), |d| {
            d.child(
                remove_button(clear, 16.)
                    .tipped("Clears the search")
                    .child(icon(Glyph::Close, theme::ICON_XS, theme::muted()))
                    .on_click(cx.listener(move |_, _, _, cx| {
                        cx.stop_propagation();
                        input.update(cx, |i, cx| i.set_text("", cx));
                        cx.notify();
                    })),
            )
        })
}

/// A one-line text field in the same frame as `search_field`: the input fills it, so its
/// placeholder shows in full and the whole frame lights while it has the keyboard.
pub fn text_field(field: &gpui::Entity<crate::input::TextInput>) -> Div {
    div()
        .h(px(28.))
        .px(px(8.))
        .flex()
        .flex_none()
        .items_center()
        .rounded(px(8.))
        .bg(theme::wash_hover())
        .border_1()
        .border_color(crate::input::frame(field, theme::ring()))
        .child(div().flex_1().min_w_0().child(field.clone()))
}

/// A panel over the page's right side. It slides in from the edge as it opens.
pub fn side_panel(id: &'static str) -> Stateful<Div> {
    let t = opening(id, OPEN_PANEL);
    let slide = theme::SPACE_24 * (1. - t);
    div()
        .id(id)
        .occlude()
        .absolute()
        .top_0()
        .right(px(-slide))
        .bottom_0()
        .w(px(PANEL_WIDTH))
        .opacity(t) // opacity: the panel fades in as it slides
        .child(opening_frames().absolute())
        // The strip the panel has not reached yet takes the pointer already, so a press under it
        // never lands on the page while the panel slides in.
        .when(slide > 0., |d| d.child(div().absolute().top_0().bottom_0().left(px(-slide)).w(px(slide)).occlude()))
}

pub const PANEL_WIDTH: f32 = 468.;

/// The search at the right of a sub-page's tab bar (Blocked activity, Diagnostics).
pub const SUB_PAGE_SEARCH: f32 = 244.;

/// The head of every side panel: an optional status (its word and dot) and what the panel is
/// about, the close button at one place, and the title in the panel-title size. Lines that
/// belong under the title are added with `.child`. A host name in a title sets `MONO` itself.
pub fn side_panel_head(
    status: Option<(&'static str, gpui::Hsla)>,
    context: Option<Div>,
    title: impl IntoElement,
    close: Stateful<Div>,
) -> Div {
    let both = status.is_some() && context.is_some();
    let frame = div().flex_none().px(px(theme::SPACE_20)).pt(px(theme::SPACE_16)).pb(px(theme::SPACE_16)).border_b_1().border_color(theme::rule());
    // With nothing to say over the title, the title and the close button share one row.
    if status.is_none() && context.is_none() {
        return frame.child(
            div()
                .min_h(px(theme::HEIGHT_REGULAR))
                .flex()
                .items_center()
                .gap(px(theme::SPACE_8))
                .child(
                    title_xl()
                        .flex_1()
                        .min_w_0()
                        .child(title),
                )
                .child(close),
        );
    }
    frame
        .child(
            div()
                .h(px(theme::HEIGHT_REGULAR))
                .flex()
                .items_center()
                .gap(px(theme::SPACE_8))
                .when_some(status, |d, (word, color)| d.child(crate::ui::status(word, color)))
                .when(both, |d| d.child(crate::ui::dot_sep()))
                .when_some(context, |d, context| d.child(context.min_w_0().type_base().text_color(theme::muted())))
                .child(div().flex_1())
                .child(close),
        )
        .child(
            title_xl()
                .mt(px(theme::SPACE_8))
                .child(title),
        )
}

/// A choice between a few views: its parts sit in one frame with a line between them. Regular
/// (28), as high as the fields, chips and buttons beside it.
pub fn segmented(parts: impl IntoIterator<Item = Stateful<Div>, IntoIter: ExactSizeIterator>) -> Div {
    segmented_at(false, parts)
}

/// The Small (24) segmented control, for one inside a panel, a menu or a toolbar of Small buttons.
pub fn segmented_small(parts: impl IntoIterator<Item = Stateful<Div>, IntoIter: ExactSizeIterator>) -> Div {
    segmented_at(true, parts)
}

fn segmented_at(small: bool, parts: impl IntoIterator<Item = Stateful<Div>, IntoIter: ExactSizeIterator>) -> Div {
    let parts: Vec<Stateful<Div>> = parts.into_iter().collect();
    let count = parts.len();
    // The segments just built are this control's: one strip.
    let seq = STRIP_SEQ.get();
    STRIP_SEQ.set(seq + 1);
    STRIP_MEMBERS.with_borrow_mut(|members| {
        for m in members.iter_mut().rev().filter(|m| m.strip == STRIP_PENDING).take(count) {
            m.strip = seq;
        }
    });
    let parts = parts.into_iter();
    div()
        .h(px(if small { theme::HEIGHT_SMALL } else { theme::HEIGHT_REGULAR }))
        .flex()
        .flex_none()
        .items_stretch()
        .rounded(px(theme::RADIUS_8))
        .bg(theme::inset())
        .border_1()
        .border_color(theme::border_float())
        .overflow_hidden()
        .children(parts.enumerate().map(|(i, part)| {
            part.when(small, |d| d.px(px(theme::SPACE_8)).type_sm())
                .when(i == 0, |d| d.rounded_l(px(theme::RADIUS_INNER)))
                .when(i > 0, |d| d.border_l_1().border_color(theme::border_control()))
                .when(i + 1 == count, |d| d.rounded_r(px(theme::RADIUS_INNER)))
        }))
}

fn segment_frame(base: Stateful<Div>, on: bool) -> Stateful<Div> {
    base.px(px(theme::SPACE_12))
        .flex()
        .flex_none()
        .items_center()
        .type_base()
        .font_weight(FontWeight::MEDIUM)
        .whitespace_nowrap()
        .when(on, |d| d.bg(theme::wash_selected()))
}

pub fn segment(id: impl Into<ElementId>, label: impl Into<SharedString>, on: bool) -> Stateful<Div> {
    let id = id.into();
    strip_join(segment_frame(action(id.clone()), on), Strip::Segments, &id, on)
        .text_color(if on { theme::text() } else { theme::muted() })
        .when(!on, |d| d.hover(|s| s.bg(theme::wash_hover()).text_color(theme::text())))
        .child(label.into())
}

/// A segment that may not be pressable now: then it shows `why` on hover, keeps its selected
/// fill when it is the chosen one, and takes no hover.
pub fn segment_if(
    id: impl Into<ElementId>,
    label: impl Into<SharedString>,
    on: bool,
    enabled: bool,
    why: impl Into<SharedString>,
) -> Stateful<Div> {
    if enabled {
        return segment(id, label, on);
    }
    disabled(segment_frame(action_if(id, false), on), why).child(label.into())
}

/// How big a button is. Small sits in a section heading or a dense row, Regular in a toolbar,
/// Large in a side panel's foot. A button and its busy and disabled forms take the same size, so
/// nothing moves when one becomes the other. A page with one bigger button names its own size.
#[derive(Clone, Copy)]
pub struct ButtonSize {
    pub height: f32,
    pub pad: f32,
    pub text: f32,
    pub line: f32,
    pub radius: f32,
}

impl ButtonSize {
    pub const SMALL: ButtonSize =
        ButtonSize { height: theme::HEIGHT_SMALL, pad: theme::SPACE_8, text: theme::TEXT_SM, line: theme::LINE_SM, radius: theme::RADIUS_6 };
    pub const REGULAR: ButtonSize =
        ButtonSize { height: theme::HEIGHT_REGULAR, pad: theme::SPACE_12, text: theme::TEXT_BASE, line: theme::LINE_BASE, radius: theme::RADIUS_8 };
    pub const LARGE: ButtonSize =
        ButtonSize { height: theme::HEIGHT_LARGE, pad: theme::SPACE_16, text: theme::TEXT_MD, line: theme::LINE_MD, radius: theme::RADIUS_8 };

    /// The button's text size with its line height.
    pub fn typeset<T: Styled>(self, d: T) -> T {
        d.text_size(px(self.text)).line_height(px(self.line))
    }

    fn frame(self, base: Stateful<Div>) -> Stateful<Div> {
        self.typeset(base).h(px(self.height))
            .px(px(self.pad))
            .flex()
            .flex_none()
            .items_center()
            .justify_center()
            .rounded(px(self.radius))
            .font_weight(FontWeight::SEMIBOLD)
            .whitespace_nowrap()
    }

    fn face(self) -> Face {
        Face { size: self, lead: None, work: None, chevron: false }
    }

    /// The button with `work`'s motion before its label, for one that can still be pressed while
    /// the work goes on: it opens the work's output. One that waits for the work is `busy`.
    pub fn working(self, work: Glyph) -> Face {
        Face { work: Some(work), ..self.face() }
    }

    /// The button with an icon before its label, colored by the caller.
    pub fn icon(self, lead: gpui::Svg) -> Face {
        self.face().icon(lead)
    }

    /// The button with a chevron after its label: it opens a menu.
    pub fn chevron(self) -> Face {
        self.face().chevron()
    }

    pub fn button(self, id: impl Into<ElementId>, label: impl Into<SharedString>, primary: bool) -> Stateful<Div> {
        self.face().button(id, label, primary)
    }

    pub fn danger(self, id: impl Into<ElementId>, label: impl Into<SharedString>) -> Stateful<Div> {
        self.face().danger(id, label)
    }

    pub fn idle(self, id: impl Into<ElementId>, label: impl Into<SharedString>, why: impl Into<SharedString>) -> Stateful<Div> {
        self.face().idle(id, label, why)
    }

    pub fn busy(self, id: impl Into<ElementId>, doing: impl Into<SharedString>) -> Stateful<Div> {
        self.face().busy_as(id, Glyph::Loading, doing)
    }

    /// A busy button whose work has a motion of its own: a push, a fetch, a review.
    pub fn busy_as(self, id: impl Into<ElementId>, work: Glyph, doing: impl Into<SharedString>) -> Stateful<Div> {
        self.face().busy_as(id, work, doing)
    }

    /// A busy button that shows only the loading arc, for a row whose button keeps its width while
    /// its answer is saved. The caller gives it the width and says what it is doing.
    pub fn busy_mark(self, id: impl Into<ElementId>) -> Stateful<Div> {
        self.frame(div().id(id))
            .border_1()
            .border_color(theme::border_control())
            .bg(theme::wash_hover())
            .child(crate::charts::working(Glyph::Loading, theme::ICON_XS, theme::working()))
    }

    pub fn ghost(self, id: impl Into<ElementId>, label: impl IntoElement, on: bool) -> Stateful<Div> {
        self.face().ghost(id, label, on)
    }

    /// A ghost button with nothing in it yet, for a face the caller builds: a picker's icon,
    /// clipped name and chevron.
    pub fn ghost_frame(self, id: impl Into<ElementId>, on: bool) -> Stateful<Div> {
        let base = self.frame(action(id)).gap(px(theme::SPACE_6)).font_weight(FontWeight::MEDIUM);
        if on {
            base.bg(theme::wash_selected()).text_color(theme::text())
        } else {
            base.text_color(theme::body()).hover(|s| s.bg(theme::wash_hover()).text_color(theme::text()))
        }
    }

    pub fn ghost_idle(self, id: impl Into<ElementId>, label: impl IntoElement, why: impl Into<SharedString>) -> Stateful<Div> {
        self.face().ghost_idle(id, label, why)
    }

    pub fn ghost_danger(self, id: impl Into<ElementId>, label: impl IntoElement) -> Stateful<Div> {
        self.face().ghost_danger(id, label)
    }

    fn arrow_frame(self, base: Stateful<Div>) -> Stateful<Div> {
        base.h(px(self.height)).w(px(self.height - theme::SPACE_4)).flex().flex_none().items_center().justify_center().rounded_r(px(self.radius))
    }

    /// The arrow half of a `split_button`: it opens the menu of the actions related to the main
    /// one, in the main one's tone, and stays lit while the menu is open.
    pub fn arrow(self, id: impl Into<ElementId>, primary: bool, open: bool) -> Stateful<Div> {
        let base = self.arrow_frame(action(id));
        if primary {
            base.bg(if open { theme::amber_hover() } else { theme::amber() })
                .hover(|s| s.bg(theme::amber_hover()))
                .active(|s| s.bg(theme::amber_pressed()))
                .child(icon(Glyph::OpensBelow, theme::ICON_SM, theme::on_accent()))
        } else {
            base.bg(if open { theme::wash_control_hover() } else { theme::fill_control() })
                .border_1()
                .border_color(theme::border_control())
                .hover(|s| s.bg(theme::wash_control_hover()))
                .child(icon(Glyph::OpensBelow, theme::ICON_SM, theme::text()))
        }
    }

    /// A split button's arrow when its menu has nothing to offer now.
    pub fn arrow_idle(self, id: impl Into<ElementId>, why: impl Into<SharedString>) -> Stateful<Div> {
        disabled(self.arrow_frame(div().id(id)).border_1().border_color(theme::ring()), why)
            .child(icon(Glyph::OpensBelow, theme::ICON_SM, theme::text_disabled()))
    }
}

/// A button's face beyond its size: an icon or a moving mark before the label, and a chevron after
/// it when the button opens a menu. Each kind of button keeps its colors; the icon is colored by the caller,
/// except in the disabled forms, which give it the disabled ink.
pub struct Face {
    size: ButtonSize,
    lead: Option<gpui::Svg>,
    work: Option<Glyph>,
    chevron: bool,
}

impl Face {
    pub fn icon(mut self, lead: gpui::Svg) -> Self {
        self.lead = Some(lead);
        self
    }

    pub fn chevron(mut self) -> Self {
        self.chevron = true;
        self
    }

    /// The icon, the label and the chevron, in that order. `ink` recolors the icon.
    fn dress(self, base: Stateful<Div>, label: impl IntoElement, ink: Option<gpui::Hsla>, chevron: gpui::Hsla) -> Stateful<Div> {
        base.when(self.lead.is_some() || self.work.is_some() || self.chevron, |d| d.gap(px(theme::SPACE_6)))
            .children(self.work.map(|work| crate::charts::working(work, theme::ICON_XS, theme::working())))
            .children(self.lead.map(|lead| match ink {
                Some(ink) => lead.text_color(ink),
                None => lead,
            }))
            .child(label)
            .when(self.chevron, |d| d.child(icon(Glyph::OpensBelow, theme::ICON_SM, chevron)))
    }

    pub fn button(self, id: impl Into<ElementId>, label: impl Into<SharedString>, primary: bool) -> Stateful<Div> {
        let base = self.size.frame(action(id));
        if primary {
            let base = base
                .bg(theme::amber())
                .text_color(theme::on_accent())
                .hover(|s| s.bg(theme::amber_hover()))
                .active(|s| s.bg(theme::amber_pressed()));
            self.dress(base, label.into(), None, theme::on_accent())
        } else {
            let base = base
                .bg(theme::fill_control())
                .border_1()
                .border_color(theme::border_control())
                .text_color(theme::text())
                .hover(|s| s.bg(theme::wash_control_hover()));
            self.dress(base, label.into(), None, theme::muted())
        }
    }

    /// A button that opens what waits for the person (`attention_button`), with this face.
    pub fn attention(self, id: impl Into<ElementId>, label: impl Into<SharedString>) -> Stateful<Div> {
        let base = self
            .size
            .frame(action(id))
            .bg(theme::tint_bg(theme::attention()))
            .border_1()
            .border_color(theme::tint_border(theme::attention()))
            .text_color(theme::attention())
            .hover(|s| s.bg(theme::tint_chip(theme::attention())));
        self.dress(base, label.into(), None, theme::attention())
    }

    pub fn danger(self, id: impl Into<ElementId>, label: impl Into<SharedString>) -> Stateful<Div> {
        let base = self
            .size
            .frame(action(id))
            .bg(theme::danger())
            .text_color(theme::on_accent())
            .hover(|s| s.bg(theme::danger_hover()))
            .active(|s| s.bg(theme::danger_pressed()));
        self.dress(base, label.into(), None, theme::on_accent())
    }

    pub fn idle(self, id: impl Into<ElementId>, label: impl Into<SharedString>, why: impl Into<SharedString>) -> Stateful<Div> {
        // Its own element: a tooltip it showed goes when the button becomes pressable, rather than
        // staying with the old reason over the enabled button.
        let id = ElementId::NamedChild(std::sync::Arc::new(id.into()), "idle".into());
        let base = disabled(self.size.frame(div().id(id)).border_1().border_color(theme::ring()), why);
        self.dress(base, label.into(), Some(theme::text_disabled()), theme::text_disabled())
    }

    /// A button whose command is running: the motion of its work (`Glyph::motion`; the loading
    /// arc when it has none of its own) and what it is doing. It takes no press until the command ends.
    pub fn busy_as(self, id: impl Into<ElementId>, work: Glyph, doing: impl Into<SharedString>) -> Stateful<Div> {
        self.size
            .frame(div().id(id))
            .gap(px(theme::SPACE_6))
            .border_1()
            .border_color(theme::border_control())
            .bg(theme::wash_hover())
            .text_color(theme::body())
            .child(crate::charts::working(work, theme::ICON_XS, theme::working()))
            .child(doing.into())
    }

    /// A quiet button: no fill until the pointer is on it, a fill while `on` (chosen, or its menu
    /// open). For the many small actions of a toolbar or a row, beside at most one loud button.
    pub fn ghost(self, id: impl Into<ElementId>, label: impl IntoElement, on: bool) -> Stateful<Div> {
        let base = self.size.ghost_frame(id, on);
        self.dress(base, label, None, theme::muted())
    }

    pub fn ghost_idle(self, id: impl Into<ElementId>, label: impl IntoElement, why: impl Into<SharedString>) -> Stateful<Div> {
        let base = disabled(self.size.frame(div().id(id)).font_weight(FontWeight::MEDIUM), why);
        self.dress(base, label, Some(theme::text_disabled()), theme::text_disabled())
    }

    /// A quiet button that destroys work, for a row that holds several actions.
    pub fn ghost_danger(self, id: impl Into<ElementId>, label: impl IntoElement) -> Stateful<Div> {
        let base = self.size.frame(action(id)).font_weight(FontWeight::MEDIUM).text_color(theme::danger()).hover(|s| s.bg(theme::tint_bg(theme::danger())));
        self.dress(base, label, None, theme::danger())
    }
}

/// An action with an arrow beside it that opens a menu of related actions. `face` is one of
/// the shared buttons, of the same size as `arrow` (`ButtonSize::arrow` or `arrow_idle`). Only the
/// face is disabled while its action cannot run: the menu still opens.
pub fn split_button(face: Stateful<Div>, arrow: Stateful<Div>) -> Div {
    div().relative().flex().flex_none().items_center().gap(px(theme::SPACE_1)).child(face.rounded_r(px(0.))).child(arrow)
}

/// A file heading's toggle (Viewed, Stage file): a Small ghost button in a frame, with a box that
/// shows its state before the word. `on` gives it the chosen fill.
pub fn header_toggle(
    id: impl Into<ElementId>,
    mark: Div,
    label: impl Into<SharedString>,
    on: bool,
    enabled: bool,
    why: impl Into<SharedString>,
) -> Stateful<Div> {
    let face = div().flex().items_center().gap(px(theme::SPACE_6)).child(mark).child(label.into());
    if enabled {
        ButtonSize::SMALL.ghost(id, face, on).border_1().border_color(theme::border_control())
    } else {
        ButtonSize::SMALL.ghost_idle(id, face, why).border_1().border_color(theme::ring())
    }
}

pub fn ghost_button(id: impl Into<ElementId>, label: impl IntoElement, on: bool) -> Stateful<Div> {
    ButtonSize::REGULAR.ghost(id, label, on)
}

pub fn button(id: impl Into<ElementId>, label: impl Into<SharedString>, primary: bool) -> Stateful<Div> {
    ButtonSize::REGULAR.button(id, label, primary)
}

/// A button that opens what waits for the person, such as pending approvals: tinted in the
/// attention color, so it reads as a state to act on beside the one amber main button.
pub fn attention_button(id: impl Into<ElementId>, label: impl Into<SharedString>) -> Stateful<Div> {
    ButtonSize::REGULAR.face().attention(id, label)
}

pub fn danger_button(id: impl Into<ElementId>, label: impl Into<SharedString>) -> Stateful<Div> {
    ButtonSize::REGULAR.danger(id, label)
}

pub fn idle_button(id: impl Into<ElementId>, label: impl Into<SharedString>, why: impl Into<SharedString>) -> Stateful<Div> {
    ButtonSize::REGULAR.idle(id, label, why)
}

pub fn busy_button(id: impl Into<ElementId>, doing: impl Into<SharedString>) -> Stateful<Div> {
    ButtonSize::REGULAR.busy(id, doing)
}

pub fn busy_button_as(id: impl Into<ElementId>, work: Glyph, doing: impl Into<SharedString>) -> Stateful<Div> {
    ButtonSize::REGULAR.busy_as(id, work, doing)
}

pub fn checkbox(id: impl Into<ElementId>, label: impl Into<SharedString>, on: bool) -> Stateful<Div> {
    checkbox_if(id, label, on, true, "")
}

/// A checkbox that may not be pressable now: then it drops its fill and says `why` on hover.
pub fn checkbox_if(
    id: impl Into<ElementId>,
    label: impl Into<SharedString>,
    on: bool,
    enabled: bool,
    why: impl Into<SharedString>,
) -> Stateful<Div> {
    let mark = check_mark(if on { CheckState::On } else { CheckState::Off }, enabled);
    let base = action_if(id, enabled).flex().items_center().gap(px(theme::SPACE_8)).child(mark).child(label.into());
    if enabled { base } else { disabled(base, why) }
}

/// What a checkbox holds: nothing, everything, or part of what it stands for (a file with some of
/// its lines staged).
#[derive(Clone, Copy, PartialEq, Debug)]
pub enum CheckState {
    Off,
    On,
    Partial,
}

impl CheckState {
    /// On, or Partial when only part of it is on, or Off.
    pub fn of(on: bool, partial: bool) -> Self {
        if partial {
            CheckState::Partial
        } else if on {
            CheckState::On
        } else {
            CheckState::Off
        }
    }
}

/// The one checkbox mark, for a control that draws its own label and takes the press itself:
/// 16 points with radius 4, filled cyan when on or partial. One that cannot be pressed now has no
/// fill and the disabled ink.
pub fn check_mark(state: CheckState, enabled: bool) -> Div {
    let ink = if enabled { theme::on_accent() } else { theme::text_disabled() };
    div()
        .size(px(16.))
        .flex_none()
        .rounded(px(theme::RADIUS_4))
        .border_1()
        .flex()
        .items_center()
        .justify_center()
        .border_color(match (state, enabled) {
            (_, false) => theme::ring(),
            (CheckState::Off, true) => theme::border_input(),
            (_, true) => theme::cyan(),
        })
        .when(enabled && state != CheckState::Off, |d| d.bg(theme::cyan()))
        .when(state == CheckState::On, |d| d.child(icon(Glyph::Ticked, 12., ink))) // scale: the check fills its 16-point box
        .when(state == CheckState::Partial, |d| d.child(div().w(px(theme::SPACE_8)).h(px(theme::SPACE_2)).rounded(px(theme::RADIUS_2)).bg(ink)))
}

/// A read-only mark that something is done, such as a finished subtask or plan step: a tinted
/// check, never a box, so it is not taken for a control.
pub fn done_mark(done: bool) -> Div {
    div()
        .size(px(16.))
        .flex_none()
        .flex()
        .items_center()
        .justify_center()
        .rounded_full()
        .when(done, |d| d.bg(theme::tint_chip(theme::success())).child(icon(Glyph::Ticked, theme::ICON_XS, theme::success())))
        .when(!done, |d| d.border_1().border_color(theme::border_input()))
}

/// A chosen row or card, as `theme::border_selected` describes. The border is there in both
/// states, so choosing moves nothing; an unchosen element sets its own border color after this.
pub fn selected_row<E: Styled>(el: E, on: bool) -> E {
    let el = el.border_1();
    if on { el.bg(theme::raised()).border_color(theme::border_selected()) } else { el.border_color(gpui::transparent_black()) }
}

/// A filter or option that is on or off: its word, a count when it has one, and its color when on.
/// Pass `theme::cyan()`, the color of a chosen option; another color only for a filter with a
/// meaning of its own, such as failed-only in `theme::danger()`.
pub fn toggle_chip(
    id: impl Into<gpui::ElementId>,
    label: impl Into<SharedString>,
    count: Option<usize>,
    on: bool,
    color: gpui::Hsla,
) -> gpui::Stateful<Div> {
    toggle_chip_lead(id, None, label, count, on, color)
}

/// A `toggle_chip` that starts with a mark, such as an agent's icon, as a sign-in button does.
pub fn toggle_chip_lead(
    id: impl Into<gpui::ElementId>,
    lead: Option<gpui::AnyElement>,
    label: impl Into<SharedString>,
    count: Option<usize>,
    on: bool,
    color: gpui::Hsla,
) -> gpui::Stateful<Div> {
    let id = id.into();
    // In a chip row (`strip_begin(Strip::Chips)`) the chips are one Tab stop.
    strip_join(action(id.clone()), Strip::Chips, &id, on)
        .h(px(theme::HEIGHT_REGULAR))
        .px(px(theme::SPACE_12))
        .flex()
        .flex_none()
        .items_center()
        .gap(px(theme::SPACE_6))
        .rounded_full()
        .type_sm()
        .font_weight(FontWeight::MEDIUM)
        .border_1()
        .when(on, |d| d.bg(theme::tint_chip(color)).border_color(alpha(color, 0.5)).text_color(color))
        .when(!on, |d| {
            d.bg(theme::wash_hover()).border_color(theme::ring()).text_color(theme::body()).hover(|s| s.bg(theme::wash_control_hover()))
        })
        .children(lead)
        .child(label.into())
        .when_some(count, |d, n| d.child(num(n.to_string()).text_color(if on { color } else { theme::muted() })))
}

pub fn disabled_menu_row(id: impl Into<ElementId>, label: impl Into<SharedString>, why: impl Into<SharedString>) -> Stateful<Div> {
    reasoned(menu_item(id, false), why, false).child(div().min_w_0().clipped(label))
}

pub(crate) fn menu_item(id: impl Into<ElementId>, enabled: bool) -> Stateful<Div> {
    action_if(id, enabled)
        .h(px(theme::ROW_MENU))
        .px(px(theme::SPACE_8))
        .flex()
        .flex_none()
        .items_center()
        .gap(px(theme::SPACE_8))
        .rounded(px(theme::RADIUS_6))
        .type_md()
        .text_color(theme::text())
        // The pointer and the keyboard highlight a row with one fill; the keyboard adds its ring.
        .when(enabled, |d| {
            d.hover(|s| s.bg(theme::wash_control_hover())).ringed(|s| s.bg(theme::wash_control_hover()).shadow(focus_ring()))
        })
}

/// A choice in a menu whose label alone does not say what it does: the label, and under it a
/// quieter line with the result. With `why`, it cannot be chosen now and says why on hover,
/// out of the Tab order as `disabled_menu_row` is.
pub fn menu_choice(
    id: impl Into<ElementId>,
    label: impl Into<SharedString>,
    does: impl Into<SharedString>,
    why: Option<SharedString>,
) -> Stateful<Div> {
    let base = action_if(id, why.is_none())
        .px(px(theme::SPACE_8))
        .py(px(theme::SPACE_6))
        .flex()
        .flex_none()
        .flex_col()
        .gap(px(theme::SPACE_2))
        .rounded(px(theme::RADIUS_6))
        .type_md();
    let base = match why {
        Some(why) => reasoned(base, why, false),
        None => base
            .text_color(theme::text())
            .hover(|s| s.bg(theme::wash_control_hover()))
            .ringed(|s| s.bg(theme::wash_control_hover()).shadow(focus_ring())),
    };
    base.child(div().child(label.into())).child(div().type_sm().text_color(theme::muted()).child(does.into()))
}

/// A choice in a menu: what it is, a quieter note beside it, and a check on the one chosen. The
/// check alone marks it: a fill is what the pointer and the keyboard highlight.
pub fn menu_row(
    id: impl Into<gpui::ElementId>,
    mark: Option<gpui::AnyElement>,
    label: String,
    note: Option<String>,
    on: bool,
) -> gpui::Stateful<Div> {
    menu_item(id, true)
        .children(mark)
        .child(div().min_w_0().clipped(label))
        .when_some(note, |d, note| {
            d.child(div().min_w_0().max_w(gpui::relative(0.46)).type_sm().text_color(theme::muted()).clipped(note))
        })
        .child(div().flex_1())
        .when(on, |d| d.child(icon(Glyph::Ticked, theme::ICON_SM, theme::cyan())))
}

#[cfg(all(test, feature = "shots"))]
mod tests {
    use super::*;

    #[test]
    fn action_names_keep_the_full_target_and_mark_controls() {
        let target = "Undo in atlas, commit bd23b4e9";
        assert_eq!(action_name(target.into()), target);
        assert_eq!(action_name("a\n\u{202e}b".into()), "a<U+000A><U+202E>b");
    }

    #[test]
    fn a_key_brings_the_ring_and_a_mouse_press_takes_it() {
        struct One;
        impl Render for One {
            fn render(&mut self, _: &mut gpui::Window, _: &mut gpui::Context<Self>) -> impl IntoElement {
                div()
            }
        }
        let mut app = gpui::TestAppContext::single();
        app.update(|cx| watch_keys(cx).detach());
        let (_, cx) = app.add_window_view(|_, _| One);
        assert!(!keys_in_use());
        cx.simulate_keystrokes("tab");
        assert!(keys_in_use());
        // A mouse move alone changes nothing: only a press or the wheel ends keyboard use.
        cx.simulate_mouse_move(gpui::point(px(4.), px(4.)), None, gpui::Modifiers::default());
        assert!(keys_in_use());
        cx.update(|_, cx| set_keys(false, cx));
        assert!(!keys_in_use());
        // A shortcut is a key-down too.
        cx.simulate_keystrokes("cmd-r");
        assert!(keys_in_use());
    }

    #[test]
    fn the_ring_comes_from_one_helper() {
        let root = std::path::Path::new(env!("CARGO_MANIFEST_DIR")).join("src");
        let mut files = Vec::new();
        crate::theme::tests::sources(&root, &root, &mut files);
        // text: the name is split so this test does not find itself.
        let raw = [".focus_", "visible("].concat();
        let found: Vec<&str> = files.iter().filter(|(_, text)| text.contains(&raw)).map(|(name, _)| name.as_str()).collect();
        assert!(found.is_empty(), "use controls::Ringed::ringed, which follows the keyboard-in-use flag: {found:?}");
        // The two places that end and start keyboard use.
        let text = |name: &str| files.iter().find(|(n, _)| n == name).map(|(_, t)| t.as_str()).unwrap_or("");
        assert!(text("main.rs").contains("controls::watch_keys(cx)"));
        assert_eq!(text("ui.rs").matches("crate::controls::set_keys(false, cx)").count(), 2);
    }
    use gpui::{Context, MouseButton, Render, Window, point};

    #[test]
    fn an_opening_runs_once_from_its_first_frame_and_again_after_a_frame_without_it() {
        assert_eq!((eased_open(0.), eased_open(1.), eased_open(2.)), (0., 1., 1.));
        assert!(eased_open(0.5) > 0.5, "eased out: most of the way by half the time");
        next_frame();
        let first = opening("test-menu", 0.05);
        // Drawn in the next frame too: it keeps going and is open once its time has passed.
        std::thread::sleep(std::time::Duration::from_millis(60));
        next_frame();
        let later = opening("test-menu", 0.05);
        assert!(first < 0.5 && later == 1., "{first} then {later}");
        // A frame went by without it: it was closed, and it opens from the start again.
        next_frame();
        next_frame();
        let reopened = opening("test-menu", 0.05);
        assert!(reopened < 0.5, "{reopened}");
    }

    #[test]
    fn an_eased_value_starts_at_its_place_and_moves_to_a_new_one() {
        next_frame();
        assert_eq!(eased("test-bar", 0.2, 0.05), 0.2, "first drawn: no motion");
        next_frame();
        let started = eased("test-bar", 0.8, 0.05);
        assert!((0.2..0.5).contains(&started), "{started}");
        std::thread::sleep(std::time::Duration::from_millis(60));
        next_frame();
        assert_eq!(eased("test-bar", 0.8, 0.05), 0.8);
        // A frame went by without it: it is at its new place at once.
        next_frame();
        next_frame();
        assert_eq!(eased("test-bar", 0.1, 0.05), 0.1);
    }

    #[test]
    fn only_the_self_test_notes_its_own_places_and_a_place_lasts_while_it_is_drawn() {
        struct Rows(usize);
        impl Render for Rows {
            fn render(&mut self, _: &mut Window, _: &mut Context<Self>) -> impl IntoElement {
                next_frame();
                div()
                    .child(placed(div().size(px(10.)), "kept"))
                    .children((0..self.0).map(|i| probe(div().size(px(10.)), move || format!("probe row {i}"))))
            }
        }
        let mut app = gpui::TestAppContext::single();
        let (view, cx) = app.add_window_view(|_, _| Rows(3));
        let draw = |cx: &mut gpui::VisualTestContext| cx.update(|window, cx| window.draw(cx).clear(cx));
        // A normal run: the self-test's keys are never built and nothing is noted for them.
        let built = std::cell::Cell::new(false);
        let _ = probe(div(), || {
            built.set(true);
            "unbuilt"
        });
        assert!(!built.get(), "a key is built only while the self-test runs");
        draw(cx);
        assert!(take_place("probe row 0").is_none());
        assert!(take_place("kept").is_some(), "a place the window reads is noted on every run");
        // Under the self-test each row is noted where it is drawn.
        set_probing(true);
        draw(cx);
        set_probing(false);
        let noted = PLACES.with_borrow(|m| (0..3).all(|i| m.contains_key(format!("probe row {i}").as_str())));
        assert!(noted, "each row is noted where it is drawn");
        // A place the last frame did not draw is let go: rows scrolled away do not pile up.
        view.update(cx, |rows, cx| {
            rows.0 = 0;
            cx.notify();
        });
        draw(cx);
        draw(cx);
        assert_eq!(PLACES.with_borrow(|m| m.keys().cloned().collect::<Vec<_>>()), vec![SharedString::from("kept")]);
    }

    #[test]
    fn a_revealed_row_moves_the_area_least_and_never_past_its_ends() {
        let b = |x: f32, y: f32, w: f32, h: f32| gpui::Bounds { origin: point(px(x), px(y)), size: gpui::size(px(w), px(h)) };
        let (view, max) = (b(0., 100., 200., 100.), point(px(0.), px(500.)));
        let at = |item, offset: f32| reveal_offset(item, view, point(px(0.), px(offset)), max).y;
        // Below the view: its bottom meets the view's bottom. Above: its top meets the top.
        assert_eq!(at(b(0., 250., 200., 20.), 0.), px(-70.));
        assert_eq!(at(b(0., 80., 200., 20.), -100.), px(-80.));
        // Shown whole already: nothing moves, so a row the wheel left in view stays put.
        assert_eq!(at(b(0., 120., 200., 20.), -40.), px(-40.));
        // Taller than the view: its top shows. Never past either end.
        assert_eq!(at(b(0., 300., 200., 150.), 0.), px(-200.));
        assert_eq!(at(b(0., 900., 200., 20.), 0.), px(-500.));
        assert_eq!(at(b(0., 20., 200., 20.), -50.), px(0.));
    }

    #[test]
    #[cfg(debug_assertions)]
    fn tab_scrolls_a_row_into_view_once_and_a_click_never_does() {
        use crate::ui::Scrolled as _;
        struct List(crate::ui::Scroll);
        impl Render for List {
            fn render(&mut self, _: &mut Window, _: &mut Context<Self>) -> impl IntoElement {
                div().size_full().child(
                    div()
                        .id("list")
                        .h(px(100.))
                        .overflow_y_scroll()
                        .flex()
                        .flex_col()
                        .children((0..20usize).map(|i| action(("row", i)).flex_none().h(px(20.)).debug_selector(move || format!("row {i}"))))
                        .scrolled(&self.0),
                )
            }
        }
        let mut app = gpui::TestAppContext::single();
        let scroll = crate::ui::Scroll::default();
        let (_view, cx) = app.add_window_view(|_, _| List(scroll.clone()));
        let draw = |cx: &mut gpui::VisualTestContext| cx.update(|window, cx| window.draw(cx).clear(cx));
        draw(cx);
        // A click on a row cut by the view's bottom focuses it and leaves the list where it is.
        let cut = cx.debug_bounds("row 5").unwrap();
        assert!(cut.bottom() > scroll.handle.bounds().bottom(), "row 5 is cut by the view");
        cx.simulate_click(cut.center(), Default::default());
        draw(cx);
        assert_eq!(scroll.handle.offset().y, px(0.), "a click does not scroll");
        // Shift-Tab from no focus lands on the last row, far below: the list shows it whole.
        cx.update(|window, cx| {
            window.blur(cx);
            window.focus_prev(cx);
            reveal_focused(window, cx);
        });
        cx.run_until_parked();
        draw(cx);
        let view = scroll.handle.bounds();
        let last = cx.debug_bounds("row 19").unwrap();
        assert!(last.top() >= view.top() && last.bottom() <= view.bottom(), "{last:?} in {view:?}");
        // The wheel moves away again: the focused row does not pull the list back on later frames.
        scroll.handle.set_offset(point(px(0.), px(0.)));
        draw(cx);
        draw(cx);
        assert_eq!(scroll.handle.offset().y, px(0.), "focus alone never scrolls again");
        // The next Tab that lands on it shows it again.
        cx.update(|window, cx| reveal_focused(window, cx));
        cx.run_until_parked();
        draw(cx);
        assert_eq!(scroll.handle.offset().y, px(-300.), "the focused last row is revealed again on the next Tab");
    }

    #[test]
    fn tab_shows_a_row_a_virtual_list_cuts_whole_and_a_click_does_not() {
        // 90 points of 20-point rows: the fifth row is cut by the bottom edge, and it is the
        // last row drawn, so Shift-Tab from no focus lands on it.
        struct Uniform(gpui::UniformListScrollHandle);
        impl Render for Uniform {
            fn render(&mut self, _: &mut Window, _: &mut Context<Self>) -> impl IntoElement {
                let rows = gpui::uniform_list("rows", 20, |range, _, _| range.map(|i| action(("row", i)).w_full().h(px(20.))).collect());
                div().size_full().child(div().h(px(90.)).child(rows.track_scroll(&self.0).reveals_uniform(&self.0).size_full()))
            }
        }
        struct Virtual(gpui::ListState);
        impl Render for Virtual {
            fn render(&mut self, _: &mut Window, _: &mut Context<Self>) -> impl IntoElement {
                let rows = gpui::list(self.0.clone(), |i, _, _| action(("row", i)).w_full().h(px(20.)).into_any_element());
                div().size_full().child(div().h(px(90.)).reveals_list(&self.0).child(rows.size_full()))
            }
        }
        let draw = |cx: &mut gpui::VisualTestContext| cx.update(|window, cx| window.draw(cx).clear(cx));
        // Clicks the cut row's visible part, then Shift-Tab from no focus and Reveal: where the
        // list stood after each.
        let press = |cx: &mut gpui::VisualTestContext, at: &dyn Fn() -> f32| {
            draw(cx);
            cx.simulate_click(point(px(20.), px(85.)), Default::default());
            draw(cx);
            let clicked = at();
            cx.update(|window, cx| {
                window.blur(cx);
                window.focus_prev(cx);
                reveal_focused(window, cx);
            });
            cx.run_until_parked();
            draw(cx);
            (clicked, at())
        };
        let mut app = gpui::TestAppContext::single();
        let handle = gpui::UniformListScrollHandle::new();
        let (_view, cx) = app.add_window_view(|_, _| Uniform(handle.clone()));
        let base = handle.0.borrow().base_handle.clone();
        assert_eq!(press(cx, &|| f32::from(base.offset().y)), (0., -10.), "uniform_list");
        let state = gpui::ListState::new(20, gpui::ListAlignment::Top, px(0.));
        let mut app = gpui::TestAppContext::single();
        let (_view, cx) = app.add_window_view(|_, _| Virtual(state.clone()));
        assert_eq!(press(cx, &|| f32::from(state.scroll_px_offset_for_scrollbar().y)), (0., -10.), "list");
    }

    #[test]
    fn a_partly_staged_file_shows_the_partial_mark_not_the_check() {
        assert_eq!(CheckState::of(true, true), CheckState::Partial);
        assert_eq!(CheckState::of(true, false), CheckState::On);
        assert_eq!(CheckState::of(false, false), CheckState::Off);
    }

    #[test]
    #[cfg(debug_assertions)]
    fn clipped_project_shows_its_full_name_and_keeps_the_row_click() {
        struct Row(usize);
        impl Render for Row {
            fn render(&mut self, _: &mut Window, cx: &mut Context<Self>) -> impl IntoElement {
                action("commit")
                    .w(px(280.))
                    .flex()
                    .flex_col()
                    .text_size(px(14.)) // scale: the clipping test measures this size
                    .line_height(px(theme::LINE_XL)) // scale: the clipping test measures this line
                    .child(div().w(px(64.)).clipped("immersive-server"))
                    .child(div().w(px(240.)).clipped("coop"))
                    .on_click(cx.listener(|this, _, _, _| this.0 += 1))
            }
        }

        let mut app = gpui::TestAppContext::single();
        let (view, cx) = app.add_window_view(|_, _| Row(0));
        for (y, selector, visible) in [(36., "tip-coop", false), (12., "tip-immersive-server", true)] {
            cx.simulate_mouse_move(point(px(6.), px(y)), None, Default::default());
            cx.dispatcher.advance_clock(std::time::Duration::from_secs(1));
            cx.run_until_parked();
            cx.update(|window, cx| window.draw(cx).clear(cx));
            assert_eq!(cx.debug_bounds(selector).is_some(), visible);
        }
        cx.simulate_click(point(px(6.), px(12.)), Default::default());
        assert_eq!(view.read_with(cx, |row, _| row.0), 1);
    }

    #[test]
    #[cfg(debug_assertions)]
    fn a_whole_value_wraps_inside_its_row_where_a_clipped_one_is_cut() {
        struct Rows;
        impl Render for Rows {
            fn render(&mut self, _: &mut Window, _: &mut Context<Self>) -> impl IntoElement {
                // A host and a path with no space to break at, each far wider than its row.
                let host = format!("tls://api.github.com.{}.evil.example:443", "a".repeat(120));
                let path = format!("{}.git/hooks/pre-commit", "deep/".repeat(40));
                let row = || div().w(px(240.)).flex().items_center().gap(px(8.));
                div()
                    .flex()
                    .flex_col()
                    .text_size(px(14.)) // scale: the wrapping test measures this size
                    .line_height(px(theme::LINE_XL)) // scale: the wrapping test measures this line
                    .child(row().child(div().whole().child(host.clone()).debug_selector(|| "host".to_owned())).child(div().flex_none().w(px(40.))))
                    .child(row().child(div().flex_1().whole().child(path).debug_selector(|| "path".to_owned())))
                    .child(row().child(div().min_w_0().clipped(host).debug_selector(|| "cut".to_owned())))
            }
        }

        let mut app = gpui::TestAppContext::single();
        let (_, cx) = app.add_window_view(|_, _| Rows);
        cx.update(|window, cx| window.draw(cx).clear(cx));
        let (host, path, cut) = (cx.debug_bounds("host").unwrap(), cx.debug_bounds("path").unwrap(), cx.debug_bounds("cut").unwrap());
        // Cut: one line. Whole: as many lines as the text needs, none wider than the row.
        assert_eq!(cut.size.height, px(theme::LINE_XL));
        assert!(host.size.height >= px(3. * theme::LINE_XL) && host.size.width <= px(192.), "{host:?}");
        assert!(path.size.height >= px(3. * theme::LINE_XL) && path.size.width <= px(240.), "{path:?}");
    }

    #[test]
    #[cfg(debug_assertions)]
    fn focus_hover_and_selection_keep_the_same_bounds() {
        struct Toolbar(bool);
        impl Render for Toolbar {
            fn render(&mut self, _: &mut Window, cx: &mut Context<Self>) -> impl IntoElement {
                div()
                    .flex()
                    .items_center()
                    .gap(px(8.))
                    .child(
                        action("leading").px(px(8.)).on_click(|_, _, _| {}).child(div().size(px(16.)).debug_selector(|| "icon".to_owned())),
                    )
                    .child(segmented([
                        segment("first", "Timeline", !self.0).debug_selector(|| "left".to_owned()),
                        segment("second", "State", self.0).debug_selector(|| "right".to_owned()).on_click(cx.listener(|this, _, _, cx| {
                            this.0 = true;
                            cx.notify();
                        })),
                    ]))
            }
        }

        let mut app = gpui::TestAppContext::single();
        let (view, cx) = app.add_window_view(|_, _| Toolbar(false));
        let bounds = |cx: &mut gpui::VisualTestContext| ["icon", "left", "right"].map(|id| cx.debug_bounds(id).unwrap());
        let initial = bounds(cx);
        cx.update(|window, cx| {
            window.focus_next(cx);
            window.draw(cx).clear(cx);
        });
        assert_eq!(bounds(cx), initial);
        let target = initial[2].center();
        cx.simulate_mouse_move(target, None, Default::default());
        cx.run_until_parked();
        assert_eq!(bounds(cx), initial);
        cx.simulate_click(target, Default::default());
        assert!(view.read_with(cx, |bar, _| bar.0));
        assert_eq!(bounds(cx), initial);
    }

    #[test]
    #[cfg(debug_assertions)]
    fn every_form_of_a_button_keeps_its_size_height() {
        struct Forms;
        impl Render for Forms {
            fn render(&mut self, _: &mut Window, _: &mut Context<Self>) -> impl IntoElement {
                let sizes = [("small", ButtonSize::SMALL), ("regular", ButtonSize::REGULAR), ("large", ButtonSize::LARGE)];
                div().flex().flex_col().items_start().children(sizes.map(|(name, size)| {
                    let tag = move |form: &'static str| move || format!("{name}-{form}");
                    div()
                        .flex()
                        .items_start()
                        .child(size.button("a", "Push", true).debug_selector(tag("button")))
                        .child(size.danger("b", "Discard").debug_selector(tag("danger")))
                        .child(size.idle("c", "Push", "Waits").debug_selector(tag("idle")))
                        .child(size.busy("d", "Pushing").debug_selector(tag("busy")))
                        .child(size.ghost("e", "Show more", false).debug_selector(tag("ghost")))
                        .child(size.ghost_idle("f", "Show more", "Waits").debug_selector(tag("ghost_idle")))
                        .child(size.arrow("g", true, false).debug_selector(tag("arrow")))
                        .child(size.arrow_idle("h", "Waits").debug_selector(tag("arrow_idle")))
                        .child(size.icon(icon(Glyph::Close, theme::ICON_SM, theme::text())).chevron().button("i", "Pick", false).debug_selector(tag("dressed")))
                }))
            }
        }
        let mut app = gpui::TestAppContext::single();
        let (_, cx) = app.add_window_view(|_, _| Forms);
        cx.update(|window, cx| window.draw(cx).clear(cx));
        for (name, size) in [("small", ButtonSize::SMALL), ("regular", ButtonSize::REGULAR), ("large", ButtonSize::LARGE)] {
            for form in ["button", "danger", "idle", "busy", "ghost", "ghost_idle", "arrow", "arrow_idle", "dressed"] {
                let bounds = cx.debug_bounds(Box::leak(format!("{name}-{form}").into_boxed_str())).unwrap();
                assert_eq!(bounds.size.height, px(size.height), "{name} {form}");
            }
        }
    }

    #[test]
    #[cfg(debug_assertions)]
    fn a_tab_is_one_height_and_its_mark_or_its_lock_says_what_it_means() {
        struct Tabs;
        impl Render for Tabs {
            fn render(&mut self, _: &mut Window, _: &mut Context<Self>) -> impl IntoElement {
                tab_bar()
                    .child(tab("checks", "Checks", None, Mark::Failed("Checks failed"), false).debug_selector(|| "checks".into()))
                    .child(
                        tab_if("files", "Files changed", Some("5".into()), Mark::None, false, false, "Opens after the first run")
                            .debug_selector(|| "files".into()),
                    )
            }
        }
        let mut app = gpui::TestAppContext::single();
        let (_, cx) = app.add_window_view(|_, _| Tabs);
        cx.update(|window, cx| window.draw(cx).clear(cx));
        let checks = cx.debug_bounds("checks").unwrap();
        let files = cx.debug_bounds("files").unwrap();
        assert_eq!(checks.size.height, px(theme::ROW_TAB));
        assert_eq!(files.size.height, px(theme::ROW_TAB));
        for (at, says) in [(checks.center(), "tip-Checks failed"), (files.center(), "tip-Opens after the first run")] {
            cx.simulate_mouse_move(point(px(600.), px(300.)), None, Default::default());
            cx.simulate_mouse_move(at, None, Default::default());
            cx.dispatcher.advance_clock(std::time::Duration::from_secs(1));
            cx.run_until_parked();
            cx.update(|window, cx| window.draw(cx).clear(cx));
            assert!(cx.debug_bounds(says).is_some(), "{says}");
        }
    }

    #[test]
    #[cfg(debug_assertions)]
    fn a_segmented_control_is_as_high_as_its_size_with_a_disabled_part() {
        struct Forms;
        impl Render for Forms {
            fn render(&mut self, _: &mut Window, _: &mut Context<Self>) -> impl IntoElement {
                let parts = || [segment("a", "State", true), segment_if("b", "Label", false, false, "Waits")];
                div()
                    .flex()
                    .flex_col()
                    .items_start()
                    .child(segmented(parts()).debug_selector(|| "regular".into()))
                    .child(segmented_small(parts()).debug_selector(|| "small".into()))
            }
        }
        let mut app = gpui::TestAppContext::single();
        let (_, cx) = app.add_window_view(|_, _| Forms);
        cx.update(|window, cx| window.draw(cx).clear(cx));
        assert_eq!(cx.debug_bounds("regular").unwrap().size.height, px(theme::HEIGHT_REGULAR));
        assert_eq!(cx.debug_bounds("small").unwrap().size.height, px(theme::HEIGHT_SMALL));
    }

    #[test]
    #[cfg(debug_assertions)]
    fn icon_buttons_come_in_three_square_sizes_and_removers_keep_a_small_target() {
        struct Forms;
        impl Render for Forms {
            fn render(&mut self, _: &mut Window, _: &mut Context<Self>) -> impl IntoElement {
                let sizes = [("inline", IconSize::INLINE), ("small", IconSize::SMALL), ("regular", IconSize::REGULAR)];
                div()
                    .flex()
                    .flex_col()
                    .items_start()
                    .gap(px(theme::SPACE_8))
                    .children(sizes.map(|(name, size)| {
                        let tag = move |form: &'static str| move || format!("{name}-{form}");
                        div()
                            .flex()
                            .items_start()
                            .child(size.button("a", Glyph::Close, "Close").debug_selector(tag("button")))
                            .child(size.button_if("b", Glyph::Close, "Close", false, "Waits").debug_selector(tag("button_if")))
                            .child(size.quiet("c", Glyph::Close, "Close", "row").debug_selector(tag("quiet")))
                    }))
                    .child(div().p(px(theme::SPACE_8)).child(remove_button("r", 16.).debug_selector(|| "remove".into())))
            }
        }
        let mut app = gpui::TestAppContext::single();
        let (_, cx) = app.add_window_view(|_, _| Forms);
        cx.update(|window, cx| window.draw(cx).clear(cx));
        for (name, size) in [("inline", IconSize::INLINE), ("small", IconSize::SMALL), ("regular", IconSize::REGULAR)] {
            for form in ["button", "button_if", "quiet"] {
                let bounds = cx.debug_bounds(Box::leak(format!("{name}-{form}").into_boxed_str())).unwrap();
                assert_eq!(bounds.size, gpui::size(px(size.size), px(size.size)), "{name} {form}");
            }
        }
        let remove = cx.debug_bounds("remove").unwrap();
        assert_eq!(remove.size, gpui::size(px(theme::HEIGHT_SMALL), px(theme::HEIGHT_SMALL)));
    }

    #[test]
    #[cfg(debug_assertions)]
    fn a_disabled_control_says_why_in_place_of_its_label() {
        struct Controls(bool);
        impl Render for Controls {
            fn render(&mut self, _: &mut Window, _: &mut Context<Self>) -> impl IntoElement {
                let on = self.0;
                div()
                    .flex()
                    .flex_col()
                    .items_start()
                    .child(icon_button_if("next", Glyph::Right, "Shows the next file", on, "This is the last file"))
                    .child(checkbox_if("pick", "Download updates", false, on, "Needs Check for updates"))
                    .child(segmented([segment_if("fast", "Fast", false, on, "Unavailable for this model")]).mt(px(theme::SPACE_8)))
            }
        }
        let mut app = gpui::TestAppContext::single();
        let (view, cx) = app.add_window_view(|_, _| Controls(false));
        // The icon button, the checkbox under it, then the segment.
        for (at, label, why) in [
            (point(px(14.), px(14.)), "tip-Shows the next file", "tip-This is the last file"),
            (point(px(8.), px(36.)), "", "tip-Needs Check for updates"),
            (point(px(14.), px(66.)), "", "tip-Unavailable for this model"),
        ] {
            for enabled in [false, true] {
                view.update(cx, |v, cx| {
                    v.0 = enabled;
                    cx.notify();
                });
                cx.simulate_mouse_move(point(px(300.), px(300.)), None, Default::default());
                cx.simulate_mouse_move(at, None, Default::default());
                cx.dispatcher.advance_clock(std::time::Duration::from_secs(1));
                cx.run_until_parked();
                cx.update(|window, cx| window.draw(cx).clear(cx));
                assert_eq!(cx.debug_bounds(why).is_some(), !enabled, "{why} while enabled is {enabled}");
                if !label.is_empty() {
                    assert_eq!(cx.debug_bounds(label).is_some(), enabled, "{label} while enabled is {enabled}");
                }
            }
        }
    }

    #[derive(Default)]
    struct LayerTest {
        covered: bool,
        hovered: bool,
        clicks: usize,
    }

    impl Render for LayerTest {
        fn render(&mut self, _: &mut Window, cx: &mut Context<Self>) -> impl IntoElement {
            div()
                .relative()
                .size(px(200.))
                .child(
                    button("under", "Open", true)
                        .size(px(100.))
                        .on_hover(cx.listener(|this, over, _, _| this.hovered = *over))
                        .on_click(cx.listener(|this, _, _, _| this.clicks += 1)),
                )
                .when(self.covered, |d| d.child(side_panel("panel").w(px(200.)).child(idle_button("disabled", "Delete", "Unavailable"))))
        }
    }

    #[test]
    fn keyboard_activation_waits_for_release() {
        let mut app = gpui::TestAppContext::single();
        let (view, cx) = app.add_window_view(|_, _| LayerTest::default());
        cx.update(|window, cx| window.focus_next(cx));
        for (i, key) in ["enter", "space"].into_iter().enumerate() {
            let keystroke = gpui::Keystroke::parse(key).unwrap();
            cx.simulate_event(gpui::KeyDownEvent { keystroke: keystroke.clone(), is_held: false, prefer_character_input: false });
            assert_eq!(view.read_with(cx, |v, _| v.clicks), i);
            cx.simulate_event(gpui::KeyUpEvent { keystroke });
            assert_eq!(view.read_with(cx, |v, _| v.clicks), i + 1);
        }
    }

    #[test]
    fn covering_a_pressed_button_cancels_the_click_and_blocks_hover() {
        let mut app = gpui::TestAppContext::single();
        let (view, cx) = app.add_window_view(|_, _| LayerTest::default());
        let at = point(px(20.), px(18.));
        let modifiers = Default::default();
        cx.simulate_mouse_move(at, None, modifiers);
        cx.simulate_click(at, modifiers);
        assert_eq!(view.read_with(cx, |v, _| (v.hovered, v.clicks)), (true, 1));
        cx.simulate_mouse_down(at, MouseButton::Left, modifiers);
        view.update(cx, |v, cx| {
            v.covered = true;
            cx.notify()
        });
        cx.simulate_mouse_up(at, MouseButton::Left, modifiers);
        cx.simulate_mouse_move(point(px(120.), px(12.)), None, modifiers);
        cx.simulate_mouse_move(at, None, modifiers);
        cx.simulate_click(at, modifiers);
        assert_eq!(view.read_with(cx, |v, _| (v.hovered, v.clicks)), (false, 1));
        view.update(cx, |v, cx| {
            v.covered = false;
            cx.notify()
        });
        cx.simulate_mouse_up(at, MouseButton::Left, modifiers);
        assert_eq!(view.read_with(cx, |v, _| v.clicks), 1);
    }
}

/// The link style with no words yet: a link that acts in place, such as a copy, adds its icon and
/// label to it; `page_link` adds a label and an arrow.
pub fn link(id: impl Into<ElementId>) -> Stateful<Div> {
    action(id)
        .flex()
        .flex_none()
        .items_center()
        .gap(px(theme::SPACE_4))
        .type_base()
        .font_weight(FontWeight::MEDIUM)
        .text_color(theme::cyan())
        .hover(|s| s.text_color(theme::text()))
}

/// The one link style: a word in the accent color with an arrow, opening a page. Every panel
/// header that leads somewhere uses it, so a person learns it once.
pub fn page_link(id: impl Into<ElementId>, label: impl Into<SharedString>, page: Page, cx: &mut Context<Shell>) -> Stateful<Div> {
    link(id)
        .on_click(cx.listener(move |this, _, _, cx| this.go(page, cx)))
        .child(label.into())
        .child(icon(Glyph::GoTo, theme::ICON_SM, theme::cyan()))
}

/// An on and off switch at the end of a row. `why` says what stops a press; the switch is then dim.
pub fn switch(id: impl Into<ElementId>, on: bool, why: Option<SharedString>) -> Stateful<Div> {
    let open = why.is_none();
    let track = div().w(px(30.)).h(px(18.)).p(px(theme::SPACE_2)).flex().flex_none().items_center().rounded_full().when(on, |d| d.justify_end());
    let track = track.bg(match (on, open) {
        (true, true) => theme::cyan(),
        (true, false) => theme::cyan().opacity(0.4), // opacity: a switch that cannot be pressed now
        _ => theme::fill_control(),
    });
    let knob = div().size(px(14.)).rounded_full().bg(if on { theme::bg() } else if open { theme::muted() } else { theme::text_disabled() });
    let base = action_if(id, open).rounded_full().child(track.child(knob));
    match why {
        Some(why) => disabled(base, why),
        None => base,
    }
}

/// A stat tile that opens what it counts: the same tile, a lighter border on hover, and a tooltip
/// that says what a press opens. The caller adds the press.
pub fn linked_tile(id: impl Into<gpui::ElementId>, tile: Div, opens: &str) -> gpui::Stateful<Div> {
    interactive(tile.id(id)).hover(|s| s.border_color(theme::border_hover())).tipped(opens.to_string())
}

#[cfg(test)]
mod bar_step_tests {
    use super::bar_step;

    #[test]
    fn left_and_right_walk_the_filled_bars() {
        let filled = [2, 5, 9];
        // With none chosen, Left starts at the newest and Right at the oldest.
        assert_eq!(bar_step(&filled, None, -1), Some(9));
        assert_eq!(bar_step(&filled, None, 1), Some(2));
        assert_eq!(bar_step(&filled, Some(5), -1), Some(2));
        assert_eq!(bar_step(&filled, Some(5), 1), Some(9));
        // The ends stay, a bar that emptied starts again, and no bars give none.
        assert_eq!(bar_step(&filled, Some(9), 1), Some(9));
        assert_eq!(bar_step(&filled, Some(4), 1), Some(5));
        assert_eq!(bar_step(&filled, Some(4), -1), Some(2));
        // The newest bar moved one place back as the hour turned.
        assert_eq!(bar_step(&filled, Some(10), 1), Some(9));
        assert_eq!(bar_step(&filled, Some(1), -1), Some(2));
        assert_eq!(bar_step(&[], None, 1), None);
    }
}

#[cfg(test)]
mod guard_tests {
    /// Every button whose press answers an approval yes, or saves with one, is built with
    /// `grants`: the statement that holds the handler names it.
    #[test]
    fn every_approval_handler_sits_on_a_guarded_control() {
        let sources = [
            ("views/network.rs", include_str!("views/network.rs")),
            ("views/tasks.rs", include_str!("views/tasks.rs")),
            ("views/review.rs", include_str!("views/review.rs")),
            ("views/secrets.rs", include_str!("views/secrets.rs")),
            ("ui.rs", include_str!("ui.rs")),
        ];
        let handlers = [
            "answer_review_click(e, true",
            "answer_services_click(e, true",
            "approve_in_console(&project",
            "answer_fork_ask(",
            "this.build_box(",
            "this.answer_build_click(",
            "this.run_queue(",
            "BranchOp::Destroy(",
            "this.delete_secret(",
        ];
        let mut seen = 0;
        for (file, text) in sources {
            let lines: Vec<&str> = text.lines().collect();
            for (i, line) in lines.iter().enumerate() {
                if !line.contains(".on_click(") || !handlers.iter().any(|h| line.contains(h)) {
                    continue;
                }
                seen += 1;
                // The button is built on this line or on the few before it.
                let built = lines[i.saturating_sub(16)..=i].join("\n");
                assert!(
                    built.contains("controls::grants(") || built.contains("controls::destroys(") || built.contains("guard_mark("),
                    "{file}:{}: a handler that grants or destroys on a control not built with grants or destroys",
                    i + 1
                );
            }
        }
        assert!(seen >= 5, "the approval handlers this test knows were not found: {seen}");
        let save = include_str!("views/network.rs");
        assert!(save.contains(r#"crate::controls::grants(save("save-settings", "Save and approve""#), "Save and approve is not built with grants");
        assert!(include_str!("pieces.rs").contains("crate::controls::destroys(act"), "a confirm card's button that destroys is not guarded");
    }
}

#[cfg(test)]
mod click_tests {
    /// The helpers that make a control the keyboard can reach, or that only wrap one.
    const HELPERS: [&str; 22] = [
        "button(", "interactive(", "action(", "action_if(", "row(", "remover(", "grants(", "destroys(", "chip(", "chip_lead(", "segment(",
        "checkbox(", "link(", "tile(", "press(", "save(", ".busy(", ".idle(", ".danger(", "pill(", "probe(", "strip_join(",
    ];

    /// The click sites on a bare `div()` in one source: a handler the pointer reaches and no key
    /// does. A site whose line, or the line before it, carries `// keys:` with the key that
    /// replaces it (or `none` and why) is not counted, nor is one that only stops the click.
    pub(super) fn raw_clicks(source: &str) -> Vec<usize> {
        let lines: Vec<&str> = source.lines().collect();
        let indent = |l: &str| l.len() - l.trim_start().len();
        let mut raw = Vec::new();
        for (i, line) in lines.iter().enumerate() {
            let text = line.trim_start();
            let Some(at) = [".on_click(", ".on_mouse_down(", ".on_mouse_up("].iter().filter_map(|c| line.find(c)).min() else { continue };
            if text.starts_with("//") || line.contains("// keys:") || (i > 0 && lines[i - 1].contains("// keys:")) {
                continue;
            }
            if line.contains("cx.stop_propagation())") && !line.contains("cx.listener") {
                continue;
            }
            // The chain's first line: this line when the chain starts on it, else the nearest
            // line above that is indented less.
            let head = if text.starts_with(".on_") { (0..i).rev().find(|j| !lines[*j].trim().is_empty() && indent(lines[*j]) < indent(line)).unwrap_or(i) } else { i };
            let before = if head == i { &line[..at] } else { lines[head] };
            // The handler is on a bare div when the last thing the chain starts from is `div()`.
            let Some(div) = before.rfind("div()") else { continue };
            if before[div..].contains("child(") || HELPERS.iter().any(|h| before[div..].contains(h) || (head != i && line[..at].contains(h))) {
                continue;
            }
            raw.push(i + 1);
        }
        raw
    }

    /// How many such sites each file has today. A new one fails this test: build the control
    /// with `action`, `row` or `interactive`, or say on its line which key replaces the click
    /// (`// keys: Return on the row`) or that none is needed and why (`// keys: none, a scrim`).
    /// A file with fewer than its number fails too, so the number only goes down.
    const RAW_TODAY: [(&str, usize); 0] = [];

    #[test]
    fn no_new_click_site_the_keyboard_cannot_reach() {
        let root = std::path::Path::new(env!("CARGO_MANIFEST_DIR")).join("src");
        let mut files = Vec::new();
        crate::theme::tests::sources(&root, &root, &mut files);
        let mut found: Vec<(String, usize)> = Vec::new();
        let mut lines = Vec::new();
        for (name, source) in &files {
            let raw = if name == "selftest.rs" || name == "controls.rs" { Vec::new() } else { raw_clicks(source) };
            if !raw.is_empty() {
                found.push((name.clone(), raw.len()));
                lines.push(format!("{name}: {raw:?}"));
            }
        }
        found.sort();
        let table: Vec<(String, usize)> = RAW_TODAY.iter().map(|(f, n)| (f.to_string(), *n)).collect();
        assert_eq!(found, table, "click sites on a bare div differ from RAW_TODAY. A new one needs a control or a `// keys:` note; a removed one lowers its number. Sites: {lines:#?}");
    }

    #[test]
    fn the_rule_tells_a_bare_div_from_a_control() {
        let raw = "let x = div()\n    .id(\"a\")\n    .on_click(f);\n";
        assert_eq!(raw_clicks(raw), vec![3]);
        let inline = "    .child(div().id(\"scrim\").on_click(f))\n";
        assert_eq!(raw_clicks(inline), vec![1]);
        let control = "let x = button(\"a\", \"Go\", true)\n    .on_click(f);\n";
        assert!(raw_clicks(control).is_empty());
        let nested = "let x = div()\n    .child(button(\"a\", \"Go\", true).on_click(f));\n";
        assert!(raw_clicks(nested).is_empty());
        let waived = "let x = div()\n    // keys: none, a scrim\n    .on_click(f);\n";
        assert!(raw_clicks(waived).is_empty());
    }

    /// The ring comes from one helper and the app's own keyboard flag, never from GPUI's
    /// `focus_visible`, which a mouse move clears.
    #[test]
    fn no_focus_visible() {
        let root = std::path::Path::new(env!("CARGO_MANIFEST_DIR")).join("src");
        let mut files = Vec::new();
        crate::theme::tests::sources(&root, &root, &mut files);
        let needle = [".focus_", "visible("].concat();
        for (name, source) in &files {
            assert!(!source.contains(&needle), "{name} styles with focus_visible: use controls::focus_ring");
        }
    }
}

#[cfg(test)]
mod strip_tests {
    use super::*;

    fn members() -> Vec<StripMember> {
        STRIP_MEMBERS.with_borrow(|m| m.clone())
    }

    #[test]
    fn a_strip_is_the_members_built_inside_it() {
        let app = gpui::TestAppContext::single();
        app.update(|cx| {
            strips_frame(|| cx.focus_handle());
            // A chip outside a chip row is a plain control, and so is a segment no control took in.
            let _alone = toggle_chip("alone", "Alone", None, true, theme::cyan());
            let _stray = segment("stray", "Stray", true);
            let _row = strip(Strip::Chips, || vec![toggle_chip("a", "A", None, false, theme::cyan()), toggle_chip("b", "B", None, true, theme::cyan())]);
            let _after = toggle_chip("after", "After", None, false, theme::cyan());
            let _control = segmented([segment("x", "X", false), segment("y", "Y", false), segment("z", "Z", false)]);
            let all = members();
            // The stray segment, the two chips and the three segments have handles; the lone chips do not.
            assert_eq!(all.len(), 6);
            assert!(strip_of(&all[0].handle).is_none(), "a segment with no control around it is in no strip");
            let (chips, at) = strip_of(&all[2].handle).expect("the second chip is in the row");
            assert_eq!((chips.len(), at, strip_entry(&chips)), (2, 1, 1));
            let (segments, at) = strip_of(&all[3].handle).expect("the first segment is in its control");
            // With none chosen, Tab stops at the first.
            assert_eq!((segments.len(), at, strip_entry(&segments)), (3, 0, 0));
            assert_ne!(chips[0].strip, segments[0].strip);
            // The next frame gives the same control the same handle, so it keeps the keyboard.
            let before = all[1].handle.clone();
            strips_frame(|| cx.focus_handle());
            let _row = strip(Strip::Chips, || vec![toggle_chip("a", "A", None, false, theme::cyan())]);
            assert!(members()[0].handle == before);
            // Two controls with one id in a frame do not share a handle.
            let _twice = strip(Strip::Chips, || vec![toggle_chip("a", "A", None, false, theme::cyan())]);
            assert!(members()[1].handle != before);
        });
    }
}
