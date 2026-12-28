//! A text field of one line or several: typing, selection with the mouse and the keyboard, moving
//! and deleting by word and by line, undo, copy, cut, paste and input methods. Adapted from Zed's GPUI text input example (Apache-2.0).

use std::cell::RefCell;
use std::ops::Range;
use std::rc::Rc;

use crate::theme::Typeset;
use crate::ui::Scrolled;
use gpui::{
    App, Bounds, ClipboardItem, Context, CursorStyle, ElementId, ElementInputHandler, Entity, EntityInputHandler, EventEmitter,
    FocusHandle, Focusable, GlobalElementId, KeyBinding, LayoutId, MouseButton, MouseDownEvent, MouseMoveEvent, MouseUpEvent, PaintQuad,
    Pixels, Point, ShapedLine, SharedString, Size, Style, TextRun, UTF16Selection, UnderlineStyle, Window, actions, div, fill, point,
    prelude::*, px, relative, size,
};
use unicode_segmentation::*;

// At a soft wrap GPUI returns the trailing edge of the previous row. The
// insertion point belongs at the leading edge of the new row, including when
// Down moves from column zero to column zero.
fn row_point(line: &gpui::WrappedLine, index: usize, height: Pixels) -> Point<Pixels> {
    let row = line.wrap_boundaries().partition_point(|b| line.runs()[b.run_ix].glyphs[b.glyph_ix].index <= index);
    let left = if row == 0 {
        px(0.)
    } else {
        let b = &line.wrap_boundaries()[row - 1];
        line.runs()[b.run_ix].glyphs[b.glyph_ix].position.x
    };
    point(line.unwrapped_layout.x_for_index(index) - left, height * row)
}

actions!(
    text_input,
    [
        Backspace,
        Delete,
        Left,
        Right,
        SelectLeft,
        SelectRight,
        SelectAll,
        Home,
        End,
        ShowCharacterPalette,
        TabNext,
        Paste,
        Cut,
        Copy,
        Submit,
        Up,
        Down,
        Escape,
        WordLeft,
        WordRight,
        SelectWordLeft,
        SelectWordRight,
        DeleteWord,
        DeleteToStart,
        SelectHome,
        SelectEnd,
        SelectUp,
        SelectDown,
        TextStart,
        TextEnd,
        SelectStart,
        SelectTextEnd,
        NewLine,
        Undo,
        Redo
    ]
);

/// Enter in the field.
pub struct Submitted;

impl EventEmitter<Submitted> for TextInput {}

/// A real insertion into an empty field. Restoring drafts with set_text is silent.
pub struct BeganWriting;
impl EventEmitter<BeganWriting> for TextInput {}

/// Keys a plain field has no use for, told to whatever is built around it: a list under the
/// field moves its highlight, a field of chips drops its last one.
#[derive(Clone, Copy, PartialEq)]
pub enum Nudge {
    Up,
    Down,
    Escape,
    /// Backspace with nothing left to delete.
    BackspaceEmpty,
    /// Return or Tab while a list is open over the field: take its picked row.
    Pick,
    /// Escape while a list is open over the field: close the list and keep the field.
    Dismiss,
}

impl EventEmitter<Nudge> for TextInput {}

thread_local! {
    static LEFT_FIELD: std::cell::Cell<bool> = const { std::cell::Cell::new(false) };
}

/// Whether Escape left a field since this was last asked. The field keeps the keyboard until the
/// shell, which knows the panel it is in, moves it.
pub fn left_field() -> bool {
    LEFT_FIELD.replace(false)
}

/// What a paste carried besides text: a picture (whether it is a PNG, and its bytes) or a file.
pub enum Carried {
    Picture(bool, Vec<u8>),
    File(std::path::PathBuf),
}

/// A paste of pictures or files into the field.
pub struct Pasted(pub Vec<Carried>);

impl EventEmitter<Pasted> for TextInput {}

/// A reader's selection came to rest, or was dropped: after a drag, a double click or a selection
/// key. Whatever is built around the reader asks `has_selection` and `selected`.
pub struct Picked;

impl EventEmitter<Picked> for TextInput {}

/// A drag in a prose reader moved the pointer to this place in the window. Whatever is built
/// around the reader may carry the selection on into the readers beside it.
pub struct Dragged(pub Point<Pixels>);

impl EventEmitter<Dragged> for TextInput {}

/// A press in a prose reader: a selection that ran over several readers is over.
pub struct Pressed;

impl EventEmitter<Pressed> for TextInput {}

/// Copy in a reader whose selection runs on into other readers: all of it is asked for.
pub struct CopySpan;

impl EventEmitter<CopySpan> for TextInput {}

/// Return in a reader that holds a selection: reply to the selected words.
pub struct ReplyAsked;

/// The reply mark at the end of a paragraph was pressed: the paragraph's text as shown.
pub struct ReplyPara(pub String);

impl EventEmitter<ReplyPara> for TextInput {}

/// Which parts of a reader carry a reply mark: none, each line of its text (a paragraph or a
/// list item), or the text as a whole (a code block).
#[derive(Clone, Copy, PartialEq, Default)]
pub enum Replies {
    #[default]
    No,
    Lines,
    Whole,
}

impl EventEmitter<ReplyAsked> for TextInput {}

/// A click on a link in a reader: a web address, or `file:<path>:<line>`.
pub struct OpenLink(pub String);

impl EventEmitter<OpenLink> for TextInput {}

/// The pointer came to rest on a link of a reader, or left it: the link's target and the window
/// point under its row where a preview can sit, with the row's top for one that sits above.
#[derive(Clone)]
pub struct HoverLink(pub Option<(String, Point<Pixels>, Pixels)>);

impl EventEmitter<HoverLink> for TextInput {}

/// The keys a text field answers, active only while one has focus.
pub fn bind_keys(cx: &mut App) {
    cx.bind_keys(keys());
}

/// A text field's keys, for `bind_keys` and the shortcut guide.
pub fn keys() -> Vec<KeyBinding> {
    let ctx = Some("TextInput");
    vec![
        KeyBinding::new("backspace", Backspace, ctx),
        KeyBinding::new("delete", Delete, ctx),
        KeyBinding::new("left", Left, ctx),
        KeyBinding::new("right", Right, ctx),
        KeyBinding::new("shift-left", SelectLeft, ctx),
        KeyBinding::new("shift-right", SelectRight, ctx),
        KeyBinding::new("cmd-a", SelectAll, ctx),
        KeyBinding::new("cmd-v", Paste, ctx),
        KeyBinding::new("cmd-c", Copy, ctx),
        KeyBinding::new("cmd-x", Cut, ctx),
        KeyBinding::new("home", Home, ctx),
        KeyBinding::new("end", End, ctx),
        KeyBinding::new("cmd-left", Home, ctx),
        KeyBinding::new("cmd-right", End, ctx),
        KeyBinding::new("enter", Submit, ctx),
        KeyBinding::new("up", Up, ctx),
        KeyBinding::new("down", Down, ctx),
        KeyBinding::new("escape", Escape, ctx),
        KeyBinding::new("alt-left", WordLeft, ctx),
        KeyBinding::new("alt-right", WordRight, ctx),
        KeyBinding::new("alt-shift-left", SelectWordLeft, ctx),
        KeyBinding::new("alt-shift-right", SelectWordRight, ctx),
        KeyBinding::new("alt-backspace", DeleteWord, ctx),
        KeyBinding::new("cmd-backspace", DeleteToStart, ctx),
        KeyBinding::new("cmd-shift-left", SelectHome, ctx),
        KeyBinding::new("cmd-shift-right", SelectEnd, ctx),
        KeyBinding::new("shift-home", SelectHome, ctx),
        KeyBinding::new("shift-end", SelectEnd, ctx),
        KeyBinding::new("shift-up", SelectUp, ctx),
        KeyBinding::new("shift-down", SelectDown, ctx),
        KeyBinding::new("cmd-up", TextStart, ctx),
        KeyBinding::new("cmd-down", TextEnd, ctx),
        KeyBinding::new("cmd-shift-up", SelectStart, ctx),
        KeyBinding::new("cmd-shift-down", SelectTextEnd, ctx),
        KeyBinding::new("shift-enter", NewLine, ctx),
        KeyBinding::new("cmd-z", Undo, ctx),
        KeyBinding::new("cmd-shift-z", Redo, ctx),
        KeyBinding::new("ctrl-cmd-space", ShowCharacterPalette, ctx),
        KeyBinding::new("tab", TabNext, ctx),
    ]
}

thread_local! {
    static LIT: std::cell::Cell<Option<gpui::EntityId>> = const { std::cell::Cell::new(None) };
    /// Each field's focus handle and its entity, for `light_focused`.
    static FIELDS: RefCell<Vec<(gpui::WeakFocusHandle, gpui::EntityId)>> = const { RefCell::new(Vec::new()) };
    /// Whether each field's frame was last drawn lit, for the window self-test.
    static DRAWN: RefCell<std::collections::HashMap<gpui::EntityId, bool>> = Default::default();
    /// The readers with links drawn since `painted_links` last took them, and where each began.
    static PAINTED: std::cell::RefCell<std::collections::HashMap<gpui::EntityId, Point<Pixels>>> = Default::default();
}

/// Where each reader with links was drawn since the last call, by its entity.
pub fn painted_links() -> std::collections::HashMap<gpui::EntityId, Point<Pixels>> {
    PAINTED.take()
}

/// Where a reader with links was drawn last, while `painted_links` has not taken it yet.
pub fn painted_at(field: gpui::EntityId) -> Option<Point<Pixels>> {
    PAINTED.with_borrow(|m| m.get(&field).copied())
}

/// Notes which field has the keyboard now, for the frames drawn in this frame. The window calls it
/// before it draws its views: a frame is drawn before the field inside it, so the field's own
/// note would reach its frame one frame late, and a frame Tab just left would stay lit for a frame.
pub fn light_focused(window: &Window, cx: &gpui::App) {
    let focused = window.focused(cx);
    let lit = FIELDS.with_borrow_mut(|fields| {
        fields.retain(|(handle, _)| handle.upgrade().is_some());
        focused.and_then(|f| fields.iter().find(|(handle, _)| *handle == f).map(|(_, field)| *field))
    });
    LIT.set(lit);
}

/// Whether this field has the keyboard, for the frame around it.
pub fn lit(field: &gpui::Entity<TextInput>) -> bool {
    LIT.get() == Some(field.entity_id())
}

/// Whether any text field or reader in the window has the keyboard, as the last frame drew it.
pub fn typing(window: &Window) -> bool {
    window.context_stack().iter().any(|context| context.contains("TextInput") || context.contains("SecretInput"))
}

/// The frame colour of a field: cyan while it has the keyboard.
pub fn frame(field: &gpui::Entity<TextInput>, rest: gpui::Hsla) -> gpui::Hsla {
    let lit = lit(field);
    DRAWN.with_borrow_mut(|m| m.insert(field.entity_id(), lit));
    if lit { crate::theme::cyan() } else { rest }
}

/// Whether the last frame drew this field's frame lit, as opposed to what `lit` says now.
pub fn drawn_lit(field: &gpui::Entity<TextInput>) -> Option<bool> {
    DRAWN.with_borrow(|m| m.get(&field.entity_id()).copied())
}

/// A bordered box around a field: its frame colour, and the shared focus ring while the field
/// has the keyboard.
pub fn framed<E: gpui::Styled>(frame_box: E, field: &gpui::Entity<TextInput>, rest: gpui::Hsla) -> E {
    let frame_box = frame_box.border_color(frame(field, rest));
    if lit(field) { frame_box.shadow(crate::controls::focus_ring()) } else { frame_box }
}

impl TextInput {
    pub fn new(placeholder: &str, cx: &mut Context<Self>) -> TextInput {
        let focus_handle = cx.focus_handle().tab_index(0).tab_stop(true);
        FIELDS.with_borrow_mut(|fields| fields.push((focus_handle.downgrade(), cx.entity_id())));
        TextInput {
            focus_handle,
            content: "".into(),
            placeholder: placeholder.to_string().into(),
            selected_range: 0..0,
            selection_reversed: false,
            marked_range: None,
            last_layout: None,
            last_bounds: None,
            is_selecting: false,
            spanning: false,
            menu: None,
            pressed_link: None,
            goal_x: None,
            scroll_x: px(0.),
            viewport: Default::default(),
            revealed: None,
            bare: false,
            invalid: false,
            area: false,
            tab_adds: false,
            tall: false,
            long: false,
            room: None,
            foot: false,
            sends: false,
            undone: Vec::new(),
            redone: Vec::new(),
            last_click: None,
            typed_last: false,
            title: false,
            fit: false,
            reader: false,
            prose: false,
            low: false,
            spans: Vec::new(),
            links: Vec::new(),
            on_link: false,
            hovered: None,
            snug: false,
            chips: false,
            picking: false,
            last_area: Default::default(),
            replies: Replies::No,
            para_hover: None,
            last_line_height: px(20.),
            measured: Default::default(),
            wrapped: Default::default(),
            shaped: Default::default(),
            columns: Default::default(),
            blink: std::cell::Cell::new((0, 0, std::time::Instant::now())),
        }
    }

    /// A field with no box of its own, for a place that already frames it.
    pub fn tab_adds(mut self) -> Self {
        self.tab_adds = true;
        self
    }

    pub fn bare(mut self) -> Self {
        self.bare = true;
        self
    }

    pub fn fit(mut self) -> Self {
        self.fit = true;
        self
    }

    pub fn area(mut self) -> Self {
        self.area = true;
        self
    }

    /// An area with the dictation microphone in its bottom left corner (`voice::inside`).
    pub fn dictated(mut self) -> Self {
        self.foot = true;
        self
    }

    /// An area that starts a few lines tall.
    pub fn tall(mut self) -> Self {
        self.tall = true;
        self
    }

    /// An area for a whole document: taller before it scrolls, in the fixed-width face.
    pub fn long(mut self) -> Self {
        (self.area, self.long) = (true, true);
        self
    }

    /// An area that is sent with Enter. Shift-enter starts a new line.
    pub fn sends(mut self) -> Self {
        self.sends = true;
        self
    }

    pub fn title(mut self) -> Self {
        self.title = true;
        self
    }

    /// Text to read, select and copy, in the fixed-width face: nothing typed changes it.
    /// How many letters fit in one row of a reader set in the one-width face. 0 until it is drawn.
    pub fn columns(&self) -> usize {
        self.columns.get()
    }

    pub fn reader(mut self) -> Self {
        self.focus_handle = self.focus_handle.tab_stop(false);
        (self.reader, self.area) = (true, true);
        self
    }

    /// Text to read, select and copy, set like the rest of the window: an agent's message.
    pub fn prose(mut self) -> Self {
        self.focus_handle = self.focus_handle.tab_stop(false);
        (self.reader, self.area, self.prose, self.low) = (true, true, true, true);
        self
    }

    /// Which parts of this reader carry a reply mark.
    pub fn replies(&self) -> Replies {
        self.replies
    }

    /// Sets which parts of this reader carry a reply mark.
    pub fn set_replies(&mut self, replies: Replies, cx: &mut Context<Self>) {
        if self.replies != replies {
            (self.replies, self.para_hover) = (replies, None);
            cx.notify();
        }
    }

    /// How far under the text's top each line that ends in a question mark starts, as last laid
    /// out. Empty before the first layout.
    pub fn question_offsets(&self) -> Vec<f32> {
        self.last_area
            .iter()
            .filter(|(start, line, _)| {
                let end = (start + line.len()).min(self.content.len());
                self.content.get(*start..end).is_some_and(|text| text.trim_end().ends_with('?'))
            })
            .map(|(_, _, y)| f32::from(*y))
            .collect()
    }

    /// The line of the text under a window point, for the reply marks.
    fn hover_para(&mut self, position: Option<Point<Pixels>>, cx: &mut Context<Self>) {
        let row = position.and_then(|p| {
            let bounds = self.last_bounds.as_ref()?;
            let y = p.y - bounds.top();
            (bounds.contains(&p) && !self.last_area.is_empty()).then(|| self.last_area.partition_point(|l| l.2 <= y).saturating_sub(1))
        });
        if row != self.para_hover {
            self.para_hover = row;
            cx.notify();
        }
    }

    /// The reply marks: one after the last line of each paragraph, list item or code block. A mark
    /// is drawn over the reader and takes no room, so the text never moves. It is faint at rest,
    /// clearer while the pointer is on its paragraph, and full under the pointer.
    fn reply_marks(&self, cx: &mut Context<Self>) -> Vec<gpui::AnyElement> {
        const MARK: f32 = 14.;
        let Some(bounds) = self.last_bounds.filter(|_| self.replies != Replies::No && self.menu.is_none()) else { return Vec::new() };
        let last = self.last_area.len().saturating_sub(1);
        let mut marks = Vec::new();
        for (row, (start, line, _)) in self.last_area.iter().enumerate() {
            let end = (start + line.len()).min(self.content.len());
            let text = match self.replies {
                Replies::Whole if row == last => self.content.as_str(),
                Replies::Lines => self.content.get(*start..end).unwrap_or(""),
                _ => continue,
            };
            if text.trim().is_empty() {
                continue;
            }
            let at = self.area_point(end);
            let x = (at.x + px(6.)).min(bounds.size.width - px(MARK)).max(px(0.));
            let y = at.y + (self.last_line_height - px(MARK)) / 2.;
            let near = self.replies == Replies::Whole || self.para_hover == Some(row);
            let text = text.to_string();
            marks.push(
                div()
                    .id(("para-reply", row))
                    .absolute()
                    .left(x)
                    .top(y)
                    .size(px(MARK))
                    .flex()
                    .items_center()
                    .justify_center()
                    .cursor_pointer()
                    .opacity(if near { 0.6 } else { 0.0 }) // opacity: a reply mark shows only while the pointer is near its line
                    .hover(|s| s.opacity(1.)) // opacity: full under the pointer
                    .tooltip(crate::pieces::tip("Reply to this paragraph"))
                    // keys: none, a mark shown beside a paragraph under the pointer
                    .on_mouse_down(
                        MouseButton::Left,
                        cx.listener(move |_, _, _, cx| {
                            cx.stop_propagation();
                            cx.emit(ReplyPara(text.clone()));
                        }),
                    )
                    .child(crate::pieces::icon(crate::glyph::Glyph::Reply, 13., crate::theme::body()))
                    .into_any_element(),
            );
        }
        marks
    }

    /// A field where files are named as `[@name]` tags.
    pub fn chips(mut self) -> Self {
        self.chips = true;
        self
    }

    // A chip is a single editable object, even when a selection starts inside its label.
    fn edit_range(&self, mut range: Range<usize>) -> Range<usize> {
        if self.chips {
            for tag in crate::markdown::chip_ranges(&self.content) {
                if range.is_empty() && tag.start < range.start && range.start < tag.end {
                    return tag.end..tag.end;
                }
                if tag.start < range.end && tag.end > range.start {
                    range = range.start.min(tag.start)..range.end.max(tag.end);
                }
            }
        }
        range
    }

    /// Puts text where the caret is, in place of what is selected.
    pub fn insert(&mut self, text: &str, cx: &mut Context<Self>) {
        if self.reader {
            return;
        }
        self.put(text, false, cx);
    }

    /// Puts text in place of what is selected as part of the edit before it: one Undo takes both
    /// back. For words that are revised as they are heard.
    pub fn revise(&mut self, text: &str, cx: &mut Context<Self>) {
        if !self.reader {
            self.put(text, true, cx);
        }
    }

    fn put(&mut self, text: &str, continuing: bool, cx: &mut Context<Self>) {
        let text = self.insertion(text, cx);
        self.record_edit(continuing);
        let range = self.edit_range(self.selected_range.clone());
        let content = format!("{}{}{}", &self.content[..range.start], text, &self.content[range.end..]);
        self.content = content.into();
        self.selected_range = range.start + text.len()..range.start + text.len();
        self.selection_reversed = false;
        self.marked_range = None;
        cx.notify();
    }

    /// A reader no wider than its text: a short message in a bubble.
    pub fn snug(mut self) -> Self {
        self.snug = true;
        self
    }

    /// An area that starts one row tall and grows with what is typed.
    pub fn low(mut self) -> Self {
        self.low = true;
        self
    }

    /// Shows text in a reader with some of its parts set heavier or in the fixed-width face.
    pub fn show_styled(
        &mut self,
        text: &str,
        spans: Vec<(std::ops::Range<usize>, u16)>,
        links: Vec<(std::ops::Range<usize>, String)>,
        cx: &mut Context<Self>,
    ) {
        if self.spans != spans || self.links != links {
            (self.spans, self.links) = (spans, links);
            cx.notify();
        }
        self.show(text, cx);
    }

    /// Expire sign-in links without disturbing a selection or a paused scroll.
    pub fn disable_links(&mut self, cx: &mut Context<Self>) {
        if !self.links.is_empty() {
            self.links.clear();
            for (_, style) in &mut self.spans {
                *style &= !crate::markdown::LINK;
            }
            cx.notify();
        }
    }

    /// The link under a point of the window, when the point is on its letters.
    fn link_at(&self, position: Point<Pixels>) -> Option<&str> {
        self.link_hit(position).map(|(_, target)| target)
    }

    /// `link_at`, with where the link's row starts.
    fn link_hit(&self, position: Point<Pixels>) -> Option<(Point<Pixels>, &str)> {
        if self.links.is_empty() || !self.area {
            return None;
        }
        let bounds = self.last_bounds.as_ref()?;
        let local = point(position.x - bounds.left(), position.y - bounds.top());
        let at = self.area_index(local);
        let near = self.area_point(at);
        // closest_index returns the insertion boundary to the right of the second
        // half of a glyph. Attribute that half to the glyph on its left.
        let glyph = if local.x < near.x { self.previous_boundary(at) } else { at };
        let (range, target) = self.links.iter().find(|(range, _)| range.contains(&glyph))?;
        let left = self.area_point(glyph);
        // The link's first letter on this row: the row it starts on, or the row's start.
        let first = self.area_point(range.start);
        let row = point(bounds.left() + if first.y == left.y { first.x } else { px(0.) }, bounds.top() + left.y);
        let right = self.area_point(self.next_boundary(glyph));
        let on = local.x >= left.x
            && (local.x < right.x || (right.y > left.y && local.x - left.x < self.last_line_height))
            && local.y >= left.y
            && local.y < left.y + self.last_line_height;
        on.then_some((row, target.as_str()))
    }

    /// Says which link the pointer rests on, when that changed. Nothing is opened.
    fn hover_link(&mut self, position: Option<Point<Pixels>>, cx: &mut Context<Self>) {
        let hit = position.filter(|_| !self.is_selecting).and_then(|p| self.link_hit(p)).map(|(row, t)| (row, t.to_string()));
        let on = hit.is_some();
        if on != self.on_link {
            self.on_link = on;
            cx.notify();
        }
        if hit.as_ref().map(|h| &h.1) != self.hovered.as_ref() {
            self.hovered = hit.as_ref().map(|h| h.1.clone());
            let line = self.last_line_height;
            cx.emit(HoverLink(hit.map(|(row, target)| (target, point(row.x, row.y + line), row.y))));
        }
    }

    /// Where each link of the text starts in the window, top down, for the keys that walk them.
    pub fn links_drawn(&self) -> Vec<(usize, Point<Pixels>)> {
        let Some(bounds) = self.last_bounds.as_ref().filter(|_| self.area) else { return Vec::new() };
        (self.links.iter().enumerate()).map(|(ix, (range, _))| (ix, bounds.origin + self.area_point(range.start))).collect()
    }

    /// The keyboard came to rest on link `ix`: says so as the pointer resting on it does, so its
    /// preview shows. Gives the link's target.
    pub fn key_link(&mut self, ix: usize, cx: &mut Context<Self>) -> Option<String> {
        let at = self.links_drawn().into_iter().find(|l| l.0 == ix)?.1;
        let target = self.links.get(ix)?.1.clone();
        self.hovered = Some(target.clone());
        cx.emit(HoverLink(Some((target.clone(), point(at.x, at.y + self.last_line_height), at.y))));
        Some(target)
    }

    /// Forgets the link the pointer rested on, whose preview went with the text under it: the
    /// next move over a link shows it again.
    pub fn forget_hover(&mut self) {
        self.hovered = None;
        self.on_link = false;
    }


    pub fn show(&mut self, text: &str, cx: &mut Context<Self>) {
        if self.content.as_ref() == text {
            return;
        }
        let kept = text.starts_with(self.content.as_ref());
        self.content = text.to_string().into();
        if !kept {
            self.cancel_drag();
            self.goal_x = None;
            self.revealed = None;
            self.selected_range = 0..0;
            self.selection_reversed = false;
        }
        cx.notify();
    }

    /// Where a place in the text is drawn in an area, from the area's top left corner.
    fn area_point(&self, index: usize) -> Point<Pixels> {
        area_point(&self.last_area, self.last_line_height, index)
    }

    /// The place in the text nearest a point of an area.
    fn area_index(&self, at: Point<Pixels>) -> usize {
        let row = self.last_area.partition_point(|l| l.2 <= at.y);
        let Some((start, line, top)) = self.last_area.get(row.saturating_sub(1)) else { return 0 };
        // A point under the last row, or in the box's padding, counts as on the nearest row.
        let rows = line.size(self.last_line_height).height;
        let y = (at.y - *top).max(px(0.)).min((rows - px(1.)).max(px(0.)));
        let local = match line.closest_index_for_position(point(at.x.max(px(0.)), y), self.last_line_height) {
            Ok(i) | Err(i) => i,
        };
        // A placeholder or the previous frame's layout may be longer than this draft.
        let index = self.content.floor_char_boundary((start + local.min(line.len())).min(self.content.len()));
        if index > *start && row_point(line, local.min(line.len()), self.last_line_height).y > y {
            // The end of a short soft-wrapped row is also the beginning
            // of the next one. Stay on the row the pointer or arrow chose.
            self.previous_boundary(index)
        } else {
            index
        }
    }

    /// Moves the caret a row up or down in an area.
    fn move_row(&mut self, down: bool, select: bool, window: &mut Window, cx: &mut Context<Self>) {
        let lh = self.last_line_height;
        let at = self.area_point(self.cursor_offset());
        let y = if down { at.y + lh * 1.5 } else { at.y - lh * 0.5 };
        let height = self.last_area.last().map(|l| l.2 + l.1.size(lh).height).unwrap_or(lh);
        let x = self.goal_x.unwrap_or(at.x);
        let to = if y < px(0.) {
            0
        } else if y > height {
            self.content.len()
        } else {
            self.area_index(point(x, y))
        };
        if select {
            self.select_to(to, window, cx)
        } else {
            self.move_to(to, window, cx)
        }
        self.goal_x = Some(x);
    }

    /// Replaces what is typed, with the cursor at the end.
    /// What the empty field shows. It draws with the field, so it notifies no one.
    pub fn placeholder(&self) -> &str {
        &self.placeholder
    }

    pub fn set_placeholder(&mut self, placeholder: &str) {
        if self.placeholder != placeholder {
            self.placeholder = placeholder.to_string().into();
        }
    }

    /// The height a long field takes, for one that shares its place with a page of the same size.
    pub fn set_room(&mut self, room: Pixels, cx: &mut Context<Self>) {
        if self.room != Some(room) {
            self.room = Some(room);
            cx.notify();
        }
    }

    pub fn set_text(&mut self, text: &str, cx: &mut Context<Self>) {
        // A reused composer may now belong to a different task, project or review.
        self.undone.clear();
        self.redone.clear();
        self.typed_last = false;
        self.cancel_drag();
        self.goal_x = None;
        self.revealed = None;
        self.scroll_x = px(0.);
        self.viewport.handle.set_offset(Point::default());
        // A field of one line never holds a line break: one would stop the window when drawn.
        self.content = if self.area { text.to_string() } else { text.replace(['\n', '\r'], " ") }.into();
        self.selected_range = self.content.len()..self.content.len();
        self.selection_reversed = false;
        self.marked_range = None;
        cx.notify();
    }

    /// Where the caret is, as a byte offset into the text.
    pub fn caret(&self) -> usize {
        self.cursor_offset()
    }

    /// Whether the last change was one typed character.
    pub fn just_typed(&self) -> bool {
        self.typed_last
    }

    /// Whether a list is open over the field and takes its Up, Down, Return, Tab and Escape.
    pub fn set_picking(&mut self, on: bool) {
        self.picking = on;
    }

    /// Selects a part of the text, so the next `insert` takes its place.
    pub fn select(&mut self, range: Range<usize>, cx: &mut Context<Self>) {
        if range.end <= self.content.len() && self.content.is_char_boundary(range.start) && self.content.is_char_boundary(range.end) {
            self.selected_range = range;
            self.selection_reversed = false;
            cx.notify();
        }
    }

    pub fn clear_selection(&mut self, cx: &mut Context<Self>) {
        self.cancel_drag();
        self.selected_range = 0..0;
        self.selection_reversed = false;
        cx.notify();
    }

    /// Lets go of the selection, with no word to whatever listens: it asked for this.
    pub fn drop_selection(&mut self, cx: &mut Context<Self>) {
        let at = self.cursor_offset();
        self.selected_range = at..at;
        self.selection_reversed = false;
        cx.notify();
    }

    pub fn spanning(&self) -> bool {
        self.spanning
    }

    /// Says whether this reader's selection runs on into other readers.
    pub fn set_spanning(&mut self, spanning: bool) {
        self.spanning = spanning;
    }

    /// Part of a selection that began in another reader and ends at `position` in this one: from
    /// this reader's start when it began above, to its end when it began below. `None` takes the
    /// whole reader. No word goes to whatever listens: it asked for this.
    pub fn span(&mut self, from_start: bool, position: Option<Point<Pixels>>, cx: &mut Context<Self>) {
        let range = match position {
            None => 0..self.content.len(),
            Some(position) => {
                let at = self.index_for_mouse_position(position);
                if from_start { 0..at } else { at..self.content.len() }
            }
        };
        if range != self.selected_range {
            self.selected_range = range;
            self.selection_reversed = false;
            cx.notify();
        }
    }

    pub fn has_selection(&self) -> bool {
        !self.selected_range.is_empty()
    }

    pub fn selected(&self) -> String {
        self.content.get(self.selected_range.clone()).unwrap_or("").to_string()
    }

    pub fn text(&self) -> String {
        self.content.to_string()
    }

    pub fn drawn_bounds(&self) -> Option<Bounds<Pixels>> {
        self.last_bounds
    }

    /// Where the last frame drew the field and the text it drew there, placeholder included.
    pub fn drawn(&self) -> Option<(Bounds<Pixels>, String)> {
        let bounds = self.last_bounds?;
        let text = match &self.last_layout {
            Some(line) if !self.area => line.text.to_string(),
            _ => self.last_area.iter().map(|(_, line, _)| line.text.as_ref()).collect::<Vec<_>>().join("\n"),
        };
        Some((bounds, text))
    }

    fn tab_next(&mut self, _: &TabNext, window: &mut Window, cx: &mut Context<Self>) {
        if self.picking {
            return cx.emit(Nudge::Pick);
        }
        if self.tab_adds && !self.content.trim().is_empty() {
            return cx.emit(Submitted);
        }
        // Through the window's own Tab, which keeps focus inside an open menu or card.
        window.dispatch_action(Box::new(crate::FocusNext), cx);
    }

    fn submit(&mut self, _: &Submit, window: &mut Window, cx: &mut Context<Self>) {
        if self.picking {
            return cx.emit(Nudge::Pick);
        }
        if self.prose {
            // A reader sends nothing; with words selected, Return asks to reply to them.
            if !self.selected_range.is_empty() {
                cx.emit(ReplyAsked);
            }
            return;
        }
        if self.area && !self.sends {
            return self.replace_text_in_range(None, "\n", window, cx);
        }
        cx.emit(Submitted);
    }
}

pub struct TextInput {
    focus_handle: FocusHandle,
    pub content: SharedString,
    placeholder: SharedString,
    bare: bool,
    /// What it holds cannot be used as it is: the frame says so.
    pub invalid: bool,
    /// A field of several lines: text wraps, Enter starts a new line, and it grows with its text.
    area: bool,
    /// A field that adds one item at a time: Tab adds what is typed, like Enter, and stays.
    tab_adds: bool,
    tall: bool,
    long: bool,
    room: Option<Pixels>,
    /// Room under the text for the microphone drawn in the area's bottom left corner.
    foot: bool,
    sends: bool,
    /// What the text and the selection were before each change, and the changes undone since.
    undone: Vec<(SharedString, Range<usize>)>,
    redone: Vec<(SharedString, Range<usize>)>,
    /// Where a drag that began with a double click started: the word under it stays selected.
    last_click: Option<Range<usize>>,
    /// The last change was one typed character.
    typed_last: bool,
    /// A large field with no box, for a title.
    title: bool,
    /// As wide as its text and no wider, so what holds it grows as you type.
    fit: bool,
    /// Text that is only read: see `reader`.
    reader: bool,
    /// A reader in the face the rest of the window is set in: see `prose`.
    prose: bool,
    /// An area that may be one row tall.
    low: bool,
    /// A reader no wider than its longest line.
    snug: bool,
    /// A field where a file is named as `[@name]`: each is drawn as a tag and deleted whole.
    chips: bool,
    /// A list is open over the field: Up, Down, Return, Tab and Escape go to the list.
    picking: bool,
    /// The parts of a reader's text set apart: see the flags in `markdown`.
    spans: Vec<(std::ops::Range<usize>, u16)>,
    /// The parts of a reader's text that open something when clicked.
    links: Vec<(std::ops::Range<usize>, String)>,
    /// Whether the pointer is on a link.
    on_link: bool,
    /// The link the pointer rests on, as last told with `HoverLink`.
    hovered: Option<String>,
    /// The lines the last frame drew, for an area: where each starts in the text, and how far down it sits.
    last_area: Rc<Area>,
    /// Which parts of this reader can be replied to, and the line the pointer is over.
    replies: Replies,
    para_hover: Option<usize>,
    /// An area's size and its shaped lines, kept while what they are made from is the same: shaping
    /// a long document again at each frame made every frame as slow as the document is long.
    measured: Rc<Kept<Same, Measure, Size<Pixels>>>,
    wrapped: Kept<Same, Shape, Rc<Area>>,
    /// How many letters of the reader's one-width face fit in a row, as last drawn. 0 before that.
    columns: std::cell::Cell<usize>,
    /// The area's lines as last shaped, each by what it is made from.
    shaped: Rc<RefCell<Shaped>>,
    last_line_height: Pixels,
    /// Where the caret was and how much text there was when it last moved, and when: the blink starts over from there.
    blink: std::cell::Cell<(usize, usize, std::time::Instant)>,
    selected_range: Range<usize>,
    selection_reversed: bool,
    marked_range: Option<Range<usize>>,
    last_layout: Option<ShapedLine>,
    last_bounds: Option<Bounds<Pixels>>,
    is_selecting: bool,
    /// The selection runs on into other readers: Copy asks for all of it.
    spanning: bool,
    /// Where a right click opened the Copy menu, in the window.
    menu: Option<gpui::Point<Pixels>>,
    pressed_link: Option<String>,
    // Preserve the intended column through shorter visual rows.
    goal_x: Option<Pixels>,
    scroll_x: Pixels,
    viewport: crate::ui::Scroll,
    revealed: Option<(usize, Pixels, Pixels)>,
}

impl TextInput {
    fn left(&mut self, _: &Left, window: &mut Window, cx: &mut Context<Self>) {
        if self.selected_range.is_empty() {
            self.move_to(self.previous_boundary(self.cursor_offset()), window, cx);
        } else {
            self.move_to(self.selected_range.start, window, cx)
        }
    }

    fn right(&mut self, _: &Right, window: &mut Window, cx: &mut Context<Self>) {
        if self.selected_range.is_empty() {
            self.move_to(self.next_boundary(self.selected_range.end), window, cx);
        } else {
            self.move_to(self.selected_range.end, window, cx)
        }
    }

    fn select_left(&mut self, _: &SelectLeft, window: &mut Window, cx: &mut Context<Self>) {
        self.select_to(self.previous_boundary(self.cursor_offset()), window, cx);
    }

    fn select_right(&mut self, _: &SelectRight, window: &mut Window, cx: &mut Context<Self>) {
        self.select_to(self.next_boundary(self.cursor_offset()), window, cx);
    }

    fn select_all(&mut self, _: &SelectAll, window: &mut Window, cx: &mut Context<Self>) {
        self.move_to(0, window, cx);
        self.select_to(self.content.len(), window, cx)
    }

    fn home(&mut self, _: &Home, window: &mut Window, cx: &mut Context<Self>) {
        self.move_to(self.line_start(self.cursor_offset()), window, cx);
    }

    fn end(&mut self, _: &End, window: &mut Window, cx: &mut Context<Self>) {
        self.move_to(self.line_end(self.cursor_offset()), window, cx);
    }

    /// Where the line containing a byte offset starts and ends. A field of one line is one line.
    fn line_start(&self, at: usize) -> usize {
        self.content[..at].rfind('\n').map(|i| i + 1).unwrap_or(0)
    }

    fn line_end(&self, at: usize) -> usize {
        self.content[at..].find('\n').map(|i| at + i).unwrap_or(self.content.len())
    }

    // A newline ends any word. Keep the whole caret line for Unicode word boundaries
    // and search past it only in the direction of travel.
    fn word_before(&self) -> usize {
        let at = self.cursor_offset();
        self.content[..self.line_end(at)].unicode_word_indices().rev().find_map(|(i, _)| (i < at).then_some(i)).unwrap_or(0)
    }

    fn word_after(&self) -> usize {
        let at = self.cursor_offset();
        let start = self.line_start(at);
        self.content[start..].unicode_word_indices().map(|(i, w)| start + i + w.len()).find(|&end| end > at).unwrap_or(self.content.len())
    }

    fn word_at(&self, at: usize) -> Range<usize> {
        let start = self.line_start(at);
        self.content[start..self.line_end(at)]
            .unicode_word_indices()
            .map(|(i, w)| start + i..start + i + w.len())
            .find(|r| r.start <= at && at <= r.end)
            .unwrap_or(at..at)
    }

    fn word_left(&mut self, _: &WordLeft, window: &mut Window, cx: &mut Context<Self>) {
        self.move_to(self.word_before(), window, cx);
    }

    fn word_right(&mut self, _: &WordRight, window: &mut Window, cx: &mut Context<Self>) {
        self.move_to(self.word_after(), window, cx);
    }

    fn select_word_left(&mut self, _: &SelectWordLeft, window: &mut Window, cx: &mut Context<Self>) {
        self.select_to(self.word_before(), window, cx);
    }

    fn select_word_right(&mut self, _: &SelectWordRight, window: &mut Window, cx: &mut Context<Self>) {
        self.select_to(self.word_after(), window, cx);
    }

    fn delete_word(&mut self, _: &DeleteWord, window: &mut Window, cx: &mut Context<Self>) {
        if self.selected_range.is_empty() {
            self.select_to(self.word_before(), window, cx);
        }
        self.replace_text_in_range(None, "", window, cx)
    }

    fn delete_to_start(&mut self, _: &DeleteToStart, window: &mut Window, cx: &mut Context<Self>) {
        if self.selected_range.is_empty() {
            self.select_to(self.line_start(self.cursor_offset()), window, cx);
        }
        self.replace_text_in_range(None, "", window, cx)
    }

    fn select_home(&mut self, _: &SelectHome, window: &mut Window, cx: &mut Context<Self>) {
        self.select_to(self.line_start(self.cursor_offset()), window, cx);
    }

    fn select_end(&mut self, _: &SelectEnd, window: &mut Window, cx: &mut Context<Self>) {
        self.select_to(self.line_end(self.cursor_offset()), window, cx);
    }

    fn select_up(&mut self, _: &SelectUp, window: &mut Window, cx: &mut Context<Self>) {
        if self.area { self.move_row(false, true, window, cx) } else { self.select_to(0, window, cx) }
    }

    fn select_down(&mut self, _: &SelectDown, window: &mut Window, cx: &mut Context<Self>) {
        if self.area { self.move_row(true, true, window, cx) } else { self.select_to(self.content.len(), window, cx) }
    }

    fn text_start(&mut self, _: &TextStart, window: &mut Window, cx: &mut Context<Self>) {
        self.move_to(0, window, cx);
    }

    fn text_end(&mut self, _: &TextEnd, window: &mut Window, cx: &mut Context<Self>) {
        self.move_to(self.content.len(), window, cx);
    }

    fn select_start(&mut self, _: &SelectStart, window: &mut Window, cx: &mut Context<Self>) {
        self.select_to(0, window, cx);
    }

    fn select_text_end(&mut self, _: &SelectTextEnd, window: &mut Window, cx: &mut Context<Self>) {
        self.select_to(self.content.len(), window, cx);
    }

    fn new_line(&mut self, _: &NewLine, window: &mut Window, cx: &mut Context<Self>) {
        if self.area {
            self.replace_text_in_range(None, "\n", window, cx);
        }
    }

    fn undo(&mut self, _: &Undo, window: &mut Window, cx: &mut Context<Self>) {
        if let Some((text, range)) = self.undone.pop().filter(|_| !self.reader) {
            self.redone.push((self.content.clone(), self.selected_range.clone()));
            self.restore(text, range, window, cx);
        }
    }

    fn redo(&mut self, _: &Redo, window: &mut Window, cx: &mut Context<Self>) {
        if let Some((text, range)) = self.redone.pop().filter(|_| !self.reader) {
            self.undone.push((self.content.clone(), self.selected_range.clone()));
            self.restore(text, range, window, cx);
        }
    }

    fn restore(&mut self, text: SharedString, range: Range<usize>, window: &mut Window, cx: &mut Context<Self>) {
        self.content = text;
        self.typed_last = false;
        self.goal_x = None;
        self.revealed = None;
        self.selected_range = range;
        self.selection_reversed = false;
        self.marked_range = None;
        window.notify_text_input_changed(&self.focus_handle);
        cx.notify();
    }

    fn up(&mut self, _: &Up, window: &mut Window, cx: &mut Context<Self>) {
        if self.area && !self.picking {
            return self.move_row(false, false, window, cx);
        }
        cx.emit(Nudge::Up);
    }

    fn down(&mut self, _: &Down, window: &mut Window, cx: &mut Context<Self>) {
        if self.area && !self.picking {
            return self.move_row(true, false, window, cx);
        }
        cx.emit(Nudge::Down);
    }

    fn escape(&mut self, _: &Escape, window: &mut Window, cx: &mut Context<Self>) {
        if self.marked_range.is_some() {
            return self.unmark_text(window, cx);
        }
        if self.picking {
            return cx.emit(Nudge::Dismiss);
        }
        // The shell places the keyboard: on the list of the panel this field is in.
        LEFT_FIELD.set(true);
        window.refresh();
        cx.emit(Nudge::Escape);
    }

    fn backspace(&mut self, _: &Backspace, window: &mut Window, cx: &mut Context<Self>) {
        if self.selected_range.is_empty() {
            let prev = self.previous_boundary(self.cursor_offset());
            if self.cursor_offset() == prev {
                if self.content.is_empty() {
                    cx.emit(Nudge::BackspaceEmpty);
                }
                return;
            }
            self.select_to(prev, window, cx);
        }
        self.replace_text_in_range(None, "", window, cx)
    }

    fn delete(&mut self, _: &Delete, window: &mut Window, cx: &mut Context<Self>) {
        if self.selected_range.is_empty() {
            let next = self.next_boundary(self.cursor_offset());
            if self.cursor_offset() == next {
                window.play_system_bell();
                return;
            }
            self.select_to(next, window, cx)
        }
        self.replace_text_in_range(None, "", window, cx)
    }

    fn on_mouse_down(&mut self, event: &MouseDownEvent, window: &mut Window, cx: &mut Context<Self>) {
        self.hover_link(None, cx);
        self.is_selecting = true;
        if self.prose {
            self.spanning = false;
            cx.emit(Pressed);
        }
        self.pressed_link = self.link_at(event.position).filter(|_| event.click_count == 1 && !event.modifiers.shift).map(str::to_owned);
        if !self.reader {
            window.request_virtual_keyboard();
        }

        let at = self.index_for_mouse_position(event.position);
        self.last_click = None;
        if event.click_count >= 3 {
            // The whole line.
            let (start, end) = (self.line_start(at), self.line_end(at));
            self.move_to(start, window, cx);
            self.select_to(end, window, cx);
            self.last_click = Some(start..end);
        } else if event.click_count == 2 {
            // The word under the pointer, or the space between two words.
            let word = self.word_at(at);
            self.move_to(word.start, window, cx);
            self.select_to(word.end, window, cx);
            self.last_click = Some(word);
        } else if event.modifiers.shift {
            self.select_to(at, window, cx);
        } else {
            self.move_to(at, window, cx)
        }
    }

    fn cancel_drag(&mut self) {
        self.is_selecting = false;
        self.last_click = None;
        self.pressed_link = None;
    }

    fn on_mouse_up(&mut self, event: &MouseUpEvent, _window: &mut Window, cx: &mut Context<Self>) {
        if let Some(target) = self.pressed_link.take()
            && self.selected_range.is_empty()
            && self.link_at(event.position) == Some(target.as_str())
        {
            cx.emit(OpenLink(target));
        }
        self.cancel_drag();
        if self.prose {
            cx.emit(Picked);
        }
    }

    fn on_mouse_move(&mut self, event: &MouseMoveEvent, window: &mut Window, cx: &mut Context<Self>) {
        if self.is_selecting && event.pressed_button != Some(MouseButton::Left) {
            self.cancel_drag();
        }
        if self.is_selecting {
            let mut at = self.index_for_mouse_position(event.position);
            // Past the reader's top or bottom the drag has all of it on that side, and may go on
            // into the reader beside it.
            if self.prose && let Some(bounds) = self.last_bounds {
                if event.position.y > bounds.bottom() {
                    at = self.content.len();
                } else if event.position.y < bounds.top() {
                    at = 0;
                }
                cx.emit(Dragged(event.position));
            }
            if at != self.cursor_offset() {
                self.pressed_link = None;
            }
            match self.last_click.clone() {
                // A drag after a double click keeps the first word and grows from it.
                Some(word) if at < word.start => {
                    self.move_to(word.end, window, cx);
                    self.select_to(at, window, cx)
                }
                Some(word) => {
                    self.move_to(word.start, window, cx);
                    self.select_to(at.max(word.end), window, cx)
                }
                None => self.select_to(at, window, cx),
            }
        } else if !self.links.is_empty() {
            self.hover_link(Some(event.position), cx);
        }
    }

    fn show_character_palette(&mut self, _: &ShowCharacterPalette, window: &mut Window, _: &mut Context<Self>) {
        window.show_character_palette();
    }

    fn paste(&mut self, _: &Paste, window: &mut Window, cx: &mut Context<Self>) {
        if self.reader {
            return;
        }
        let Some(item) = cx.read_from_clipboard() else { return };
        // A picture or files on the clipboard are for whatever is built around the field.
        let mut carried = Vec::new();
        for entry in item.entries() {
            match entry {
                gpui::ClipboardEntry::Image(image) if image.format == gpui::ImageFormat::Png || image.format == gpui::ImageFormat::Jpeg => {
                    carried.push(Carried::Picture(image.format == gpui::ImageFormat::Png, image.bytes.clone()))
                }
                gpui::ClipboardEntry::ExternalPaths(paths) => carried.extend(paths.paths().iter().cloned().map(Carried::File)),
                _ => {}
            }
        }
        if !carried.is_empty() {
            return cx.emit(Pasted(carried));
        }
        if let Some(text) = item.text() {
            self.replace_text_in_range(None, &text, window, cx);
        }
    }

    fn copy(&mut self, _: &Copy, _: &mut Window, cx: &mut Context<Self>) {
        if self.spanning {
            return cx.emit(CopySpan);
        }
        if !self.selected_range.is_empty() {
            let text = &self.content[self.edit_range(self.selected_range.clone())];
            // A reader shows what a box wrote, so its hidden characters stay off the clipboard.
            // A field holds what the person typed, and that is copied as it is.
            let text = if self.reader { crate::model::copied(text) } else { text.to_string() };
            cx.write_to_clipboard(ClipboardItem::new_string(text));
        }
    }
    fn cut(&mut self, _: &Cut, window: &mut Window, cx: &mut Context<Self>) {
        if !self.selected_range.is_empty() {
            cx.write_to_clipboard(ClipboardItem::new_string(self.content[self.edit_range(self.selected_range.clone())].to_string()));
            self.replace_text_in_range(None, "", window, cx)
        }
    }

    fn move_to(&mut self, offset: usize, window: &Window, cx: &mut Context<Self>) {
        self.goal_x = None;
        self.revealed = None;
        self.typed_last = false;
        // A key ends a selection that ran on into other readers too.
        let spanned = !self.is_selecting && std::mem::take(&mut self.spanning);
        if self.prose && !self.is_selecting && (!self.selected_range.is_empty() || spanned) {
            cx.emit(Picked); // a key dropped the selection
        }
        self.selected_range = offset..offset;
        self.selection_reversed = false;
        window.notify_text_selection_changed(&self.focus_handle);
        cx.notify()
    }

    fn cursor_offset(&self) -> usize {
        if self.selection_reversed { self.selected_range.start } else { self.selected_range.end }
    }

    fn index_for_mouse_position(&self, position: Point<Pixels>) -> usize {
        if self.content.is_empty() {
            return 0;
        }

        if self.area {
            let Some(bounds) = self.last_bounds.as_ref() else { return 0 };
            return self.area_index(point(position.x - bounds.left(), position.y - bounds.top()));
        }
        let (Some(bounds), Some(line)) = (self.last_bounds.as_ref(), self.last_layout.as_ref()) else {
            return 0;
        };
        // One line: only how far along the pointer is matters, so a click in the box's
        // padding above or under the text lands on the nearest character too.
        self.content.floor_char_boundary(line.closest_index_for_x(position.x - bounds.left() + self.scroll_x).min(self.content.len()))
    }

    fn select_to(&mut self, offset: usize, window: &Window, cx: &mut Context<Self>) {
        self.goal_x = None;
        self.revealed = None;
        self.typed_last = false;
        if self.selection_reversed {
            self.selected_range.start = offset
        } else {
            self.selected_range.end = offset
        };
        if self.selected_range.end < self.selected_range.start {
            self.selection_reversed = !self.selection_reversed;
            self.selected_range = self.selected_range.end..self.selected_range.start;
        }
        window.notify_text_selection_changed(&self.focus_handle);
        if self.prose && !self.is_selecting {
            cx.emit(Picked); // a selection key; a drag says so when the button comes up
        }
        cx.notify()
    }

    fn offset_from_utf16(text: &str, offset: usize) -> usize {
        let prefix = &text.as_bytes()[..offset.min(text.len())];
        if prefix.is_ascii() {
            return prefix.len();
        }
        let mut utf8_offset = 0;
        let mut utf16_count = 0;

        for ch in text.chars() {
            if utf16_count >= offset {
                break;
            }
            utf16_count += ch.len_utf16();
            utf8_offset += ch.len_utf8();
        }

        utf8_offset
    }

    fn offset_to_utf16(&self, offset: usize) -> usize {
        self.content[..self.content.ceil_char_boundary(offset)].encode_utf16().count()
    }

    fn range_to_utf16(&self, range: &Range<usize>) -> Range<usize> {
        let start = self.offset_to_utf16(range.start);
        start..if range.start == range.end { start } else { self.offset_to_utf16(range.end) }
    }

    fn range_from_utf16(&self, range_utf16: &Range<usize>) -> Range<usize> {
        let start = Self::offset_from_utf16(&self.content, range_utf16.start);
        start..if range_utf16.start == range_utf16.end { start } else { Self::offset_from_utf16(&self.content, range_utf16.end) }
    }

    fn record_edit(&mut self, continuing: bool) {
        if !continuing {
            self.undone.push((self.content.clone(), self.selected_range.clone()));
            if self.undone.len() > 200 {
                self.undone.remove(0);
            }
        }
        self.typed_last = false;
        self.goal_x = None;
        self.revealed = None;
        self.redone.clear();
    }

    // Keep the entire string available for context (e.g. flags and joined emoji),
    // but begin each search at the caret, even in a long transcript.
    fn previous_boundary(&self, offset: usize) -> usize {
        GraphemeCursor::new(offset, self.content.len(), true).prev_boundary(&self.content, 0).unwrap().unwrap_or(0)
    }

    fn next_boundary(&self, offset: usize) -> usize {
        let len = self.content.len();
        GraphemeCursor::new(offset, len, true).next_boundary(&self.content, 0).unwrap().unwrap_or(len)
    }

    fn insertion<'a>(&self, text: &'a str, cx: &mut Context<Self>) -> std::borrow::Cow<'a, str> {
        if self.content.is_empty() && !text.is_empty() {
            cx.emit(BeganWriting);
        }
        if !self.area && text.contains(['\n', '\r']) { text.replace(['\n', '\r'], " ").into() } else { text.into() }
    }
}

impl EntityInputHandler for TextInput {
    fn text_for_range(
        &mut self,
        range_utf16: Range<usize>,
        actual_range: &mut Option<Range<usize>>,
        _window: &mut Window,
        _cx: &mut Context<Self>,
    ) -> Option<String> {
        let range = self.range_from_utf16(&range_utf16);
        actual_range.replace(self.range_to_utf16(&range));
        Some(self.content[range].to_string())
    }

    fn selected_text_range(
        &mut self,
        _ignore_disabled_input: bool,
        _window: &mut Window,
        _cx: &mut Context<Self>,
    ) -> Option<UTF16Selection> {
        Some(UTF16Selection { range: self.range_to_utf16(&self.selected_range), reversed: self.selection_reversed })
    }

    fn set_selected_text_range(&mut self, range_utf16: Range<usize>, window: &mut Window, cx: &mut Context<Self>) {
        self.goal_x = None;
        self.revealed = None;
        self.typed_last = false;
        self.selected_range = self.range_from_utf16(&range_utf16);
        self.selection_reversed = false;
        window.notify_text_selection_changed(&self.focus_handle);
        cx.notify();
    }

    fn text_length_utf16(&mut self, _window: &mut Window, _cx: &mut Context<Self>) -> Option<usize> {
        Some(self.content.encode_utf16().count())
    }

    fn marked_text_range(&self, _window: &mut Window, _cx: &mut Context<Self>) -> Option<Range<usize>> {
        self.marked_range.as_ref().map(|range| self.range_to_utf16(range))
    }

    fn unmark_text(&mut self, window: &mut Window, cx: &mut Context<Self>) {
        self.marked_range = None;
        window.notify_text_input_changed(&self.focus_handle);
        cx.notify();
    }

    fn replace_text_in_range(&mut self, range_utf16: Option<Range<usize>>, new_text: &str, window: &mut Window, cx: &mut Context<Self>) {
        if self.reader {
            return;
        }
        let text = self.insertion(new_text, cx);
        let new_text = text.as_ref();
        let range = range_utf16
            .as_ref()
            .map(|range_utf16| self.range_from_utf16(range_utf16))
            .or(self.marked_range.clone())
            .unwrap_or(self.selected_range.clone());

        let range = self.edit_range(range);
        let typing = new_text.chars().next().is_some_and(|c| c.len_utf8() == new_text.len() && !c.is_whitespace());
        if self.marked_range.is_none() {
            self.record_edit(typing && self.typed_last && range.is_empty() && range == self.selected_range);
        }
        self.typed_last = typing;
        self.content = (self.content[0..range.start].to_owned() + new_text + &self.content[range.end..]).into();
        self.selected_range = range.start + new_text.len()..range.start + new_text.len();
        self.selection_reversed = false;
        self.marked_range.take();
        window.notify_text_input_changed(&self.focus_handle);
        cx.notify();
    }

    fn replace_and_mark_text_in_range(
        &mut self,
        range_utf16: Option<Range<usize>>,
        new_text: &str,
        new_selected_range_utf16: Option<Range<usize>>,
        window: &mut Window,
        cx: &mut Context<Self>,
    ) {
        if self.reader {
            return;
        }
        let text = self.insertion(new_text, cx);
        let new_text = text.as_ref();
        let range = range_utf16
            .as_ref()
            .map(|range_utf16| self.range_from_utf16(range_utf16))
            .or(self.marked_range.clone())
            .unwrap_or(self.selected_range.clone());
        let range = self.edit_range(range);
        if self.marked_range.is_none() {
            self.record_edit(false);
        }
        self.content = (self.content[0..range.start].to_owned() + new_text + &self.content[range.end..]).into();
        if !new_text.is_empty() {
            self.marked_range = Some(range.start..range.start + new_text.len());
        } else {
            self.marked_range = None;
        }
        self.selected_range = new_selected_range_utf16
            .map(|selected| {
                let at = |n| range.start + Self::offset_from_utf16(new_text, n);
                at(selected.start)..at(selected.end)
            })
            .unwrap_or_else(|| range.start + new_text.len()..range.start + new_text.len());
        self.selection_reversed = false;

        window.notify_text_input_changed(&self.focus_handle);
        cx.notify();
    }

    fn bounds_for_range(
        &mut self,
        range_utf16: Range<usize>,
        bounds: Bounds<Pixels>,
        _window: &mut Window,
        _cx: &mut Context<Self>,
    ) -> Option<Bounds<Pixels>> {
        if self.area {
            let range = self.range_from_utf16(&range_utf16);
            let a = self.area_point(range.start);
            let b = self.area_point(range.end);
            let end = if a.y == b.y { b.x } else { bounds.size.width };
            return Some(Bounds::new(bounds.origin + a, size((end - a.x).max(px(0.)), self.last_line_height)));
        }
        let last_layout = self.last_layout.as_ref()?;
        if last_layout.text != self.content {
            return None;
        }
        let range = self.range_from_utf16(&range_utf16);
        Some(Bounds::from_corners(
            point(bounds.left() - self.scroll_x + last_layout.x_for_index(range.start), bounds.top()),
            point(bounds.left() - self.scroll_x + last_layout.x_for_index(range.end), bounds.bottom()),
        ))
    }

    fn selection_bounds_for_range(
        &mut self,
        range_utf16: Range<usize>,
        bounds: Bounds<Pixels>,
        window: &mut Window,
        cx: &mut Context<Self>,
    ) -> Vec<Bounds<Pixels>> {
        self.bounds_for_range(range_utf16, bounds, window, cx).into_iter().collect()
    }

    fn character_index_for_point(&mut self, point: gpui::Point<Pixels>, _window: &mut Window, _cx: &mut Context<Self>) -> Option<usize> {
        self.last_bounds?.localize(&point)?;
        let utf8_index = self.index_for_mouse_position(point);
        Some(self.offset_to_utf16(utf8_index))
    }
}

/// The lines of an area: where each starts in the text, the line, and how far down it sits.
type Area = Vec<(usize, Rc<gpui::WrappedLine>, Pixels)>;

fn area_point(area: &Area, height: Pixels, index: usize) -> Point<Pixels> {
    let row = area.partition_point(|l| l.0 <= index);
    let Some((start, line, top)) = area.get(row.saturating_sub(1)) else { return Point::default() };
    let at = row_point(line, index.saturating_sub(*start).min(line.len()), height);
    point(at.x, *top + at.y)
}
/// What an area's size is made from, after its text: its runs, the type size, the width, the line
/// height, its fewest rows and whether it is snug.
type Measure = (Vec<TextRun>, Pixels, Pixels, Pixels, usize, bool);
/// What an area's lines are made from, after its text: its runs, the type size, the width and the
/// line height.
type Shape = (Vec<TextRun>, Pixels, Pixels, Pixels);

/// A text, the same as another long one only when it is the same copy: comparing a long document
/// letter by letter at every frame would cost what keeping its layout saves. The copy is held, so
/// its address is not given to another text while it is compared. A short text is kept inside
/// each copy, at the copy's own address, so it is compared by its letters.
#[derive(Clone)]
struct Same(SharedString);

impl PartialEq for Same {
    fn eq(&self, other: &Self) -> bool {
        let (a, b) = (&self.0, &other.0);
        a.len() == b.len() && (a.as_ptr() == b.as_ptr() || (a.len() <= 256 && a == b))
    }
}

/// What `make` gives for a text and the rest of `key`, made again only once the key is not among
/// the last few. Layout measures an area at more than one width in a frame, so one kept value
/// would be made each time; a new text lets go of what was kept for the others. Nothing is kept
/// when `make` gives nothing.
type Kept<T, K, V> = RefCell<Vec<((T, K), V)>>;

/// An area's shaped lines by what each is made from: its letters, how they are set and the width.
/// A long text that changes, as a console's does with each line a command prints, shapes only the
/// lines that are new.
#[derive(Default)]
struct Shaped {
    calls: u32,
    lines: std::collections::HashMap<u64, (Rc<gpui::WrappedLine>, u32)>,
}

/// Under this many lines a text is shaped whole: there is too little to save.
const SHAPED_APART: usize = 24;

fn shape_area(
    window: &mut Window,
    text: &SharedString,
    runs: &[TextRun],
    font_size: Pixels,
    width: Pixels,
    shaped: &RefCell<Shaped>,
) -> Option<Vec<Rc<gpui::WrappedLine>>> {
    use std::hash::{Hash, Hasher};
    if text.bytes().filter(|b| *b == b'\n').take(SHAPED_APART).count() < SHAPED_APART {
        let lines = window.text_system().shape_text(text.clone(), font_size, runs, Some(width), None).ok()?;
        return Some(lines.into_iter().map(Rc::new).collect());
    }
    let mut shaped = shaped.borrow_mut();
    shaped.calls = shaped.calls.wrapping_add(1);
    let calls = shaped.calls;
    let ink = |h: &mut std::collections::hash_map::DefaultHasher, c: gpui::Hsla| [c.h, c.s, c.l, c.a].map(f32::to_bits).hash(h);
    let mut rest = runs.iter().filter(|run| run.len > 0);
    let mut run = rest.next().cloned();
    let (mut out, mut own) = (Vec::new(), Vec::<TextRun>::new());
    for line in text.split('\n') {
        // This line's part of the runs, which are given for the whole text.
        own.clear();
        let mut left = line.len();
        while left > 0 {
            let Some(from) = run.as_mut() else { break };
            let len = from.len.min(left);
            own.push(TextRun { len, ..from.clone() });
            from.len -= len;
            left -= len;
            if from.len == 0 {
                run = rest.next().cloned();
            }
        }
        // The line's end belongs to a run too.
        if let Some(from) = run.as_mut() {
            from.len -= 1;
            if from.len == 0 {
                run = rest.next().cloned();
            }
        }
        let mut h = std::collections::hash_map::DefaultHasher::new();
        (line, f32::from(font_size).to_bits(), f32::from(width).to_bits()).hash(&mut h);
        for run in &own {
            (run.len, &run.font, run.underline.is_some(), run.strikethrough.is_some(), run.background_color.is_some()).hash(&mut h);
            ink(&mut h, run.color);
            for c in [run.background_color, run.underline.and_then(|u| u.color), run.strikethrough.and_then(|s| s.color)].into_iter().flatten() {
                ink(&mut h, c);
            }
        }
        let key = h.finish();
        if let Some((was, used)) = shaped.lines.get_mut(&key)
            && was.text.as_ref() == line
        {
            *used = calls;
            out.push(was.clone());
            continue;
        }
        let made = window.text_system().shape_text(SharedString::new(line), font_size, &own, Some(width), None).ok()?;
        let made = Rc::new(made.into_iter().next()?);
        shaped.lines.insert(key, (made.clone(), calls));
        out.push(made);
    }
    // An area is measured at more than one width in a frame: keep what the last few calls used.
    if shaped.lines.len() > out.len() * 4 + 64 {
        shaped.lines.retain(|_, (_, used)| calls.wrapping_sub(*used) < 4);
    }
    Some(out)
}

fn kept<T: PartialEq, K: PartialEq, V: Clone>(slot: &Kept<T, K, V>, key: (T, K), make: impl FnOnce(&K) -> Option<V>) -> Option<V> {
    if let Some((_, value)) = slot.borrow().iter().find(|(was, _)| *was == key) {
        return Some(value.clone());
    }
    let value = make(&key.1)?;
    let mut slot = slot.borrow_mut();
    slot.retain(|((text, _), _)| *text == key.0);
    if slot.len() == 3 {
        slot.remove(0);
    }
    slot.push((key, value.clone()));
    Some(value)
}

/// The rows, in order from the top, whose span reaches into `from..to`; `span` gives a row's top
/// and bottom.
fn in_view<T>(rows: &[T], span: impl Fn(&T) -> (Pixels, Pixels), from: Pixels, to: Pixels) -> Range<usize> {
    let start = rows.partition_point(|r| span(r).1 <= from);
    let end = rows.partition_point(|r| span(r).0 < to);
    start..end.max(start)
}

struct TextElement {
    input: Entity<TextInput>,
}

struct PrepaintState {
    scroll_x: Pixels,
    line: Option<ShapedLine>,
    area: Rc<Area>,
    cursor: Option<PaintQuad>,
    selection: Vec<PaintQuad>,
}

impl Element for TextElement {
    type RequestLayoutState = ();
    type PrepaintState = PrepaintState;

    fn id(&self) -> Option<ElementId> {
        None
    }

    fn source_location(&self) -> Option<&'static core::panic::Location<'static>> {
        None
    }

    fn request_layout(
        &mut self,
        _id: Option<&GlobalElementId>,
        _inspector_id: Option<&gpui::InspectorElementId>,
        window: &mut Window,
        cx: &mut App,
    ) -> (LayoutId, Self::RequestLayoutState) {
        let mut style = Style::default();
        style.size.width = relative(1.).into();
        let input = self.input.read(cx);
        if input.area {
            // As tall as its text wrapped to the width it is given, and never under two rows.
            let text = if input.content.is_empty() { input.placeholder.clone() } else { input.content.clone() };
            let text_style = window.text_style();
            let (font, font_size, line_height) =
                (text_style.font(), text_style.font_size.to_pixels(window.rem_size()), window.line_height());
            let spans = if input.content.is_empty() { Vec::new() } else { input.spans.clone() };
            let least = if input.low { 1 } else { 2 };
            let snug = input.snug;
            let measured = input.measured.clone();
            let shaped = input.shaped.clone();
            let id = window.request_measured_layout(style, move |known, available, window, _| {
                let width = known.width.or(match available.width {
                    gpui::AvailableSpace::Definite(w) => Some(w),
                    _ => None,
                });
                let width = width.unwrap_or(px(320.));
                let run = TextRun {
                    len: text.len(),
                    font: font.clone(),
                    color: crate::theme::text(),
                    background_color: None,
                    underline: None,
                    strikethrough: None,
                };
                let runs = styled_runs(text.len(), &run, &spans);
                let key = (Same(text.clone()), (runs, font_size, width, line_height, least, snug));
                kept(&measured, key, |(runs, ..)| {
                    let lines = shape_area(window, &text, runs, font_size, width, &shaped)?;
                    // A snug reader is only as wide as its longest line, when no line wraps.
                    let width = if snug && lines.iter().all(|l| l.wrap_boundaries.is_empty()) {
                        lines.iter().map(|l| l.unwrapped_layout.width).fold(px(0.), |a, b| a.max(b)) + px(2.)
                    } else {
                        width
                    };
                    let rows = lines.iter().map(|l| l.wrap_boundaries.len() + 1).sum::<usize>();
                    Some(size(width, line_height * rows.max(least) as f32))
                })
                .unwrap_or_else(|| size(width, line_height * least as f32))
            });
            return (id, ());
        }
        style.size.height = window.line_height().into();
        if input.fit {
            let text = if input.content.is_empty() { input.placeholder.clone() } else { input.content.clone() };
            let text_style = window.text_style();
            let run = TextRun {
                len: text.len(),
                font: text_style.font(),
                color: crate::theme::text(),
                background_color: None,
                underline: None,
                strikethrough: None,
            };
            let width = window.text_system().shape_line(text, text_style.font_size.to_pixels(window.rem_size()), &[run], None).width;
            style.size.width = (width + px(3.)).into();
        }
        (window.request_layout(style, [], cx), ())
    }

    fn prepaint(
        &mut self,
        _id: Option<&GlobalElementId>,
        _inspector_id: Option<&gpui::InspectorElementId>,
        bounds: Bounds<Pixels>,
        _request_layout: &mut Self::RequestLayoutState,
        window: &mut Window,
        cx: &mut App,
    ) -> Self::PrepaintState {
        let input = self.input.read(cx);
        let content = input.content.clone();
        let selected_range = input.selected_range.clone();
        let cursor = input.cursor_offset();
        let style = window.text_style();

        let (display_text, text_color) =
            if content.is_empty() { (input.placeholder.clone(), crate::theme::muted()) } else { (content, style.color) };

        let run = TextRun {
            len: display_text.len(),
            font: style.font(),
            color: text_color,
            background_color: None,
            underline: None,
            strikethrough: None,
        };
        let runs = if let Some(marked_range) = input.marked_range.as_ref() {
            vec![
                TextRun { len: marked_range.start, ..run.clone() },
                TextRun {
                    len: marked_range.end - marked_range.start,
                    underline: Some(UnderlineStyle { color: Some(run.color), thickness: px(1.0), wavy: false }),
                    ..run.clone()
                },
                TextRun { len: display_text.len() - marked_range.end, ..run },
            ]
            .into_iter()
            .filter(|run| run.len > 0)
            .collect()
        } else if input.chips && !input.content.is_empty() {
            // Each tag's brackets are its padding: there, but not drawn.
            use crate::markdown::{CHIP, UNSEEN};
            let tags: Vec<(std::ops::Range<usize>, u16)> = crate::markdown::chip_ranges(&display_text)
                .into_iter()
                .flat_map(|r| [(r.start..r.start + 2, CHIP | UNSEEN), (r.start + 2..r.end - 1, CHIP), (r.end - 1..r.end, CHIP | UNSEEN)])
                .collect();
            styled_runs(display_text.len(), &run, &tags)
        } else if !input.spans.is_empty() && !input.content.is_empty() {
            styled_runs(display_text.len(), &run, &input.spans)
        } else {
            vec![run]
        };

        let font_size = style.font_size.to_pixels(window.rem_size());
        let (was_at, was_len, since) = input.blink.get();
        let since = if was_at != cursor || was_len != input.content.len() {
            let now = std::time::Instant::now();
            input.blink.set((cursor, input.content.len(), now));
            now
        } else {
            since
        };
        let lit = (since.elapsed().as_millis() / 530) % 2 == 0;
        if input.area {
            let line_height = window.line_height();
            let width = bounds.size.width;
            if input.reader && !input.prose {
                let font = window.text_system().resolve_font(&style.font());
                if let Ok(cell) = window.text_system().em_advance(font, font_size)
                    && cell > px(0.)
                {
                    input.columns.set((width / cell) as usize);
                }
            }
            let key = (Same(display_text.clone()), (runs, font_size, width, line_height));
            let area = kept(&input.wrapped, key, |(runs, ..)| {
                let shaped = shape_area(window, &display_text, runs, font_size, width, &input.shaped)?;
                let mut area = Vec::new();
                let (mut start, mut top) = (0usize, px(0.));
                for line in shaped {
                    let (len, height) = (line.len(), line.size(line_height).height);
                    area.push((start, line, top));
                    start += len + 1;
                    top += height;
                }
                Some(Rc::new(area))
            })
            .unwrap_or_default();
            let place = |index| area_point(&area, line_height, index);
            let typed = !input.content.is_empty();
            let at = if typed { place(cursor) } else { Point::default() };
            let caret = fill(
                Bounds::new(point(bounds.left() + caret_x(at.x), bounds.top() + at.y + px(1.5)), size(px(1.5), line_height - px(3.))),
                if lit { crate::theme::cyan() } else { gpui::transparent_black() },
            );
            let mut selection = Vec::new();
            if typed && !selected_range.is_empty() {
                let (a, b) = (place(selected_range.start), place(selected_range.end));
                let tint = crate::theme::alpha(crate::theme::cyan(), 0.3);
                let rect = |x0: Pixels, x1: Pixels, y: Pixels, h: Pixels| {
                    fill(Bounds::new(point(bounds.left() + x0, bounds.top() + y), size((x1 - x0).max(px(0.)), h)), tint)
                };
                if a.y == b.y {
                    selection.push(rect(a.x, b.x, a.y, line_height));
                } else {
                    selection.push(rect(a.x, bounds.size.width, a.y, line_height));
                    selection.push(rect(px(0.), bounds.size.width, a.y + line_height, b.y - a.y - line_height));
                    selection.push(rect(px(0.), b.x, b.y, line_height));
                }
            }
            return PrepaintState {
                scroll_x: px(0.),
                line: None,
                area,
                cursor: (selected_range.is_empty() && !input.reader).then_some(caret),
                selection,
            };
        }
        let line = window.text_system().shape_line(display_text, font_size, &runs, None);

        let cursor_pos = line.x_for_index(cursor);
        let width = (bounds.size.width - px(2.)).max(px(0.));
        // A field nobody types in shows how its text starts.
        let scroll_x = match input.focus_handle.is_focused(window) {
            true => input.scroll_x.min((line.width - width).max(px(0.))).min(cursor_pos).max(cursor_pos - width),
            false => px(0.),
        };
        let left = bounds.left() - scroll_x;
        let inset = px(1.5);
        let (selection, cursor) = if selected_range.is_empty() {
            (
                Vec::new(),
                Some(fill(
                    Bounds::new(point(left + caret_x(cursor_pos), bounds.top() + inset), size(px(1.5), bounds.bottom() - bounds.top() - inset * 2.)),
                    if lit { crate::theme::cyan() } else { gpui::transparent_black() },
                )),
            )
        } else {
            (
                vec![fill(
                    Bounds::from_corners(
                        point(left + line.x_for_index(selected_range.start), bounds.top()),
                        point(left + line.x_for_index(selected_range.end), bounds.bottom()),
                    ),
                    crate::theme::alpha(crate::theme::cyan(), 0.3),
                )],
                None,
            )
        };
        PrepaintState { scroll_x, line: Some(line), area: Default::default(), cursor, selection }
    }

    fn paint(
        &mut self,
        _id: Option<&GlobalElementId>,
        _inspector_id: Option<&gpui::InspectorElementId>,
        bounds: Bounds<Pixels>,
        _request_layout: &mut Self::RequestLayoutState,
        prepaint: &mut Self::PrepaintState,
        window: &mut Window,
        cx: &mut App,
    ) {
        let focus_handle = self.input.read(cx).focus_handle.clone();
        window.handle_input(&focus_handle, ElementInputHandler::new(bounds, self.input.clone()), cx);
        // A Div stops receiving moves at its clipped edge. Keep the active
        // selection moving beyond it so caret reveal can scroll the next row in.
        // The whole gesture can arrive before the next paint.
        let field = self.input.clone();
        // The field hears a move only over itself: one anywhere else, or a scroll that carries
        // the text away, ends a link's preview.
        if !self.input.read(cx).links.is_empty() {
            PAINTED.with_borrow_mut(|m| m.insert(field.entity_id(), bounds.origin));
        }
        if self.input.read(cx).para_hover.is_some() {
            // The pointer left the reader: its reply marks go faint again.
            let left = field.clone();
            window.on_mouse_event(move |event: &MouseMoveEvent, phase, _, cx| {
                if phase == gpui::DispatchPhase::Bubble && !bounds.contains(&event.position) {
                    left.update(cx, |input, cx| input.hover_para(None, cx));
                }
            });
        }
        if self.input.read(cx).hovered.is_some() {
            let (moved, scrolled) = (field.clone(), field.clone());
            window.on_mouse_event(move |event: &MouseMoveEvent, phase, _, cx| {
                if phase == gpui::DispatchPhase::Bubble && !bounds.contains(&event.position) {
                    moved.update(cx, |input, cx| input.hover_link(None, cx));
                }
            });
            window.on_mouse_event(move |_: &gpui::ScrollEvent, phase, _, cx| {
                if phase == gpui::DispatchPhase::Bubble {
                    scrolled.update(cx, |input, cx| input.hover_link(None, cx));
                }
            });
        }
        window.on_mouse_event(move |event: &MouseMoveEvent, phase, window, cx| {
            if phase == gpui::DispatchPhase::Capture && field.read(cx).is_selecting {
                field.update(cx, |input, cx| {
                    if input.focus_handle.is_focused(window) {
                        input.on_mouse_move(event, window, cx);
                    } else {
                        input.cancel_drag();
                    }
                });
            }
        });
        for selection in prepaint.selection.drain(..) {
            window.paint_quad(selection)
        }
        let line_height = window.line_height();
        let area = std::mem::take(&mut prepaint.area);
        // Only the lines in view are painted: a long document sits in a scrolling area that shows a
        // screenful of it.
        let view = window.content_mask().bounds;
        let span = |(_, line, top): &(usize, Rc<gpui::WrappedLine>, Pixels)| (*top, *top + line.size(line_height).height);
        let shown = in_view(&area, span, view.top() - bounds.top(), view.bottom() - bounds.top());
        for (_, line, top) in &area[shown] {
            // A tag's fill goes under its letters.
            let _ = line.paint_background(
                point(bounds.left(), bounds.top() + *top),
                line_height,
                gpui::TextAlign::Left,
                Some(bounds),
                window,
                cx,
            );
            let _ = line.paint(point(bounds.left(), bounds.top() + *top), line_height, gpui::TextAlign::Left, Some(bounds), window, cx);
        }
        // A file's tag: a small sign in the room its opening bracket takes, a picture's frame
        // for a picture and a sheet for any other file. A folder's tag, whose name ends in a
        // slash, has a folder: a tab over a wide sheet with no writing.
        let marks: Vec<(usize, bool, bool)> = {
            let input = self.input.read(cx);
            let starts: Vec<usize> = if input.content.is_empty() {
                Vec::new()
            } else if input.chips {
                crate::markdown::chip_ranges(&input.content).into_iter().map(|r| r.start).collect()
            } else {
                let both = crate::markdown::CHIP | crate::markdown::UNSEEN;
                input
                    .spans
                    .iter()
                    .filter(|(r, how)| how & both == both && r.len() == 2 && input.content.get(r.clone()) == Some("[@"))
                    .map(|(r, _)| r.start)
                    .collect()
            };
            starts
                .into_iter()
                .map(|at| {
                    let name = input.content[at..].split(']').next().unwrap_or("").to_ascii_lowercase();
                    (at, [".png", ".jpg", ".jpeg", ".gif", ".webp"].iter().any(|ext| name.ends_with(ext)), name.ends_with('/'))
                })
                .collect()
        };
        for (at, picture, folder) in marks {
            let Some((start, line, top)) = area.iter().find(|(start, line, _)| *start <= at && at < *start + line.len().max(1)) else {
                continue;
            };
            let place = row_point(line, at - start, line_height);
            let color = gpui::hsla(0., 0., 1., 0.55);
            let (w, h) = if picture { (px(12.), px(10.)) } else if folder { (px(12.), px(9.)) } else { (px(9.), px(11.)) };
            let origin = point(bounds.left() + place.x + px(3.5), bounds.top() + *top + place.y + (line_height - h) / 2.);
            window.paint_quad(gpui::quad(
                Bounds::new(origin, size(w, h)),
                px(2.),
                gpui::transparent_black(),
                px(1.2),
                color,
                gpui::BorderStyle::default(),
            ));
            if picture {
                // The sun in the picture's corner.
                window.paint_quad(
                    gpui::fill(Bounds::new(origin + point(px(2.8), px(2.6)), size(px(2.6), px(2.6))), color).corner_radii(px(1.3)),
                );
            } else if folder {
                // The folder's tab, on its top edge at the left.
                window.paint_quad(gpui::fill(Bounds::new(origin + point(px(0.), px(-1.6)), size(px(5.), px(1.8))), color).corner_radii(px(0.9)));
            } else {
                // Two lines of writing on the sheet.
                for y in [3.4, 6.2] {
                    window.paint_quad(gpui::fill(Bounds::new(origin + point(px(2.4), px(y)), size(px(4.2), px(1.))), color));
                }
            }
        }
        let line = prepaint.line.take();
        if let Some(line) = &line {
            let _ = line.paint(bounds.origin - point(prepaint.scroll_x, px(0.)), line_height, gpui::TextAlign::Left, None, window, cx);
        }

        if focus_handle.is_focused(window)
            && let Some(cursor) = prepaint.cursor.take()
        {
            window.paint_quad(cursor);
            // The shell clock also drives the caret blink.
        }

        self.input.update(cx, |input, _cx| {
            input.scroll_x = prepaint.scroll_x;
            input.last_layout = line;
            input.last_area = area;
            input.last_line_height = line_height;
            input.last_bounds = Some(bounds);
            if input.area && !input.reader {
                let scroll = &input.viewport.handle;
                let view = scroll.bounds();
                let cursor = input.cursor_offset();
                let row = input.area_point(cursor).y;
                let next = focus_handle.is_focused(window).then_some((cursor, row, view.size.width));
                // A wheel gesture alone must never snap back to the caret.
                if next.is_some() && next != input.revealed && view.size.height > px(0.) {
                    let top = bounds.top() + row;
                    let dy = (view.top() - top).max(px(0.)) - (top + line_height - view.bottom()).max(px(0.));
                    let old = scroll.offset();
                    let y = (old.y + dy).clamp(-scroll.max_offset().y, px(0.));
                    if old.y != y {
                        scroll.set_offset(point(old.x, y));
                        window.request_animation_frame();
                    }
                }
                input.revealed = next;
            }
        });
    }
}

/// Where the caret's left edge goes for a caret at `x` in its line. At the start of a line it
/// stands in the room the field keeps before its text (`CARET_ROOM`): drawn from the line's start
/// it covered the first letter's left edge, the bar of a T or the foot of an A.
fn caret_x(x: Pixels) -> Pixels {
    if x <= px(0.) { px(-CARET_ROOM) } else { x }
}

/// The room a field keeps to the left of its text, inside what it clips, for the caret at a
/// line's start. A field that has no padding there takes it with a negative margin, so its
/// text stays where it was.
const CARET_ROOM: f32 = crate::theme::SPACE_2;

/// The runs that set `len` bytes of text: `base` throughout, with each span set apart by its flags.
fn styled_runs(len: usize, base: &TextRun, spans: &[(std::ops::Range<usize>, u16)]) -> Vec<TextRun> {
    use crate::markdown as md;
    let mut runs = Vec::new();
    let mut at = 0;
    for (range, kind) in spans {
        if range.start < at || range.end > len || range.is_empty() {
            continue;
        }
        if range.start > at {
            runs.push(TextRun { len: range.start - at, ..base.clone() });
        }
        let mut run = TextRun { len: range.len(), ..base.clone() };
        let term = kind & md::TERM != 0;
        if kind & md::BOLD != 0 {
            run.font.weight = gpui::FontWeight::SEMIBOLD;
        }
        if kind & md::ITALIC != 0 {
            // The window's face has no slanted cut: the system's, drawn to the same lines, has.
            // A terminal's text keeps its face, so its columns stay in line.
            if !term {
                run.font.family = crate::theme::SYSTEM.into();
            }
            run.font.style = gpui::FontStyle::Italic;
        }
        if kind & md::MONO != 0 {
            run.font.family = crate::theme::MONO.into();
        }
        if kind & md::FIGURES != 0 {
            run.font.features = crate::theme::tnum();
        }
        if kind & md::STRIKE != 0 && !term {
            run.color = crate::theme::muted();
            run.strikethrough = Some(gpui::StrikethroughStyle { thickness: px(1.), color: Some(crate::theme::muted()) });
        }
        if kind & md::LINK != 0 && !term {
            run.color = crate::theme::cyan();
        }
        if kind & md::ADDED != 0 && !term {
            run.color = crate::theme::success();
        }
        if kind & md::REMOVED != 0 {
            run.color = crate::theme::danger();
        }
        if kind & md::DIM != 0 {
            run.color = crate::theme::muted();
        }
        // A terminal's colour, softened to sit on this ground.
        match (kind >> md::INK_SHIFT) & 15 {
            0 => {}
            1 | 9 => run.color = crate::theme::danger(),
            2 | 10 => run.color = crate::theme::success(),
            3 | 11 => run.color = crate::theme::amber(),
            4 | 12 => run.color = crate::theme::ansi_blue(),
            5 | 13 => run.color = crate::theme::ansi_magenta(),
            6 | 14 => run.color = crate::theme::cyan(),
            7 | 15 => run.color = crate::theme::text(),
            _ => run.color = crate::theme::muted(),
        }
        if term {
            if kind & md::STRIKE != 0 {
                run.strikethrough = Some(gpui::StrikethroughStyle { thickness: px(1.), color: Some(run.color) });
            }
            if kind & md::TERM_UNDERLINE != 0 {
                run.underline = Some(UnderlineStyle { color: Some(run.color), thickness: px(1.), wavy: false });
            }
            if kind & md::TERM_INVERSE != 0 {
                run.background_color = Some(run.color);
                run.color = crate::theme::rail();
            }
        } else if kind & md::CHIP != 0 {
            run.background_color = Some(crate::theme::white(0.10)); // wash: a file tag drawn as a highlight inside text, stronger than a tag's fill since it has no padding
            // A tag whose file is gone keeps its muted, struck-through name.
            run.color = if kind & md::STRIKE != 0 { crate::theme::muted() } else { crate::theme::text() };
        }
        if kind & md::UNSEEN != 0 {
            run.color = gpui::transparent_black();
        }
        runs.push(run);
        at = range.end;
    }
    if at < len {
        runs.push(TextRun { len: len - at, ..base.clone() });
    }
    runs
}

impl Render for TextInput {
    fn render(&mut self, window: &mut Window, cx: &mut Context<Self>) -> impl IntoElement {
        let focused = self.focus_handle.is_focused(window);
        // Whoever frames this field colours that frame while it has focus. They are drawn before
        // it, so a change here draws the window once more.
        let me = cx.entity_id();
        let was = LIT.get() == Some(me);
        if focused != was && (focused || was) {
            LIT.set(focused.then_some(me));
            window.refresh();
        }
        div()
            .flex()
            .items_center()
            .key_context("TextInput")
            .track_focus(&self.focus_handle(cx))
            .cursor(if self.on_link { CursorStyle::PointingHand } else { CursorStyle::IBeam })
            .on_action(cx.listener(Self::backspace))
            .on_action(cx.listener(Self::delete))
            .on_action(cx.listener(Self::left))
            .on_action(cx.listener(Self::right))
            .on_action(cx.listener(Self::select_left))
            .on_action(cx.listener(Self::select_right))
            .on_action(cx.listener(Self::select_all))
            .on_action(cx.listener(Self::home))
            .on_action(cx.listener(Self::end))
            .on_action(cx.listener(Self::show_character_palette))
            .on_action(cx.listener(Self::paste))
            .on_action(cx.listener(Self::cut))
            .on_action(cx.listener(Self::copy))
            .on_action(cx.listener(Self::submit))
            .on_action(cx.listener(Self::tab_next))
            .on_action(cx.listener(Self::up))
            .on_action(cx.listener(Self::down))
            .on_action(cx.listener(Self::escape))
            .on_action(cx.listener(Self::word_left))
            .on_action(cx.listener(Self::word_right))
            .on_action(cx.listener(Self::select_word_left))
            .on_action(cx.listener(Self::select_word_right))
            .on_action(cx.listener(Self::delete_word))
            .on_action(cx.listener(Self::delete_to_start))
            .on_action(cx.listener(Self::select_home))
            .on_action(cx.listener(Self::select_end))
            .on_action(cx.listener(Self::select_up))
            .on_action(cx.listener(Self::select_down))
            .on_action(cx.listener(Self::text_start))
            .on_action(cx.listener(Self::text_end))
            .on_action(cx.listener(Self::select_start))
            .on_action(cx.listener(Self::select_text_end))
            .on_action(cx.listener(Self::new_line))
            .on_action(cx.listener(Self::undo))
            .on_action(cx.listener(Self::redo))
            // keys: none, the text field's own pointer handling
            .on_mouse_down(MouseButton::Left, cx.listener(Self::on_mouse_down))
            // keys: none, the text field's own pointer handling
            .on_mouse_down(
                MouseButton::Right,
                cx.listener(|this, event: &MouseDownEvent, window, cx| {
                    // A right click outside the selection of a field that can be typed in moves
                    // the caret there, as a Mac field does; a selection is kept for Copy.
                    if this.selected_range.is_empty() && !this.reader {
                        let at = this.index_for_mouse_position(event.position);
                        this.move_to(at, window, cx);
                    }
                    let focus = this.focus_handle.clone();
                    window.focus(&focus, cx);
                    this.menu = Some(event.position);
                    cx.stop_propagation();
                    cx.notify();
                }),
            )
            .children(self.menu.map(|at| self.context_menu(at, cx)))
            // keys: none, the text field's own pointer handling
            .on_mouse_up(MouseButton::Left, cx.listener(Self::on_mouse_up))
            .on_mouse_up_out(MouseButton::Left, cx.listener(|this, _, _, _| this.cancel_drag()))
            .on_mouse_move(cx.listener(|this, event: &MouseMoveEvent, window, cx| {
                if this.replies != Replies::No {
                    this.hover_para(Some(event.position), cx);
                }
                if !this.is_selecting && !this.links.is_empty() {
                    this.on_mouse_move(event, window, cx);
                }
            }))
            .when(self.replies != Replies::No, |d| d.relative())
            .children(self.reply_marks(cx))
            .when(!self.bare && !self.area && !self.title, |d| {
                let d = d.h(px(36.)).px(px(crate::theme::SPACE_12)).rounded(px(crate::theme::RADIUS_8)).bg(crate::theme::inset()).border_1();
                if self.invalid { d.border_color(crate::theme::danger()) } else if focused { d.border_color(crate::theme::cyan()).shadow(crate::controls::focus_ring()) } else { d.border_color(crate::theme::border_field()) }
            })
            .when(self.tall, |d| d.min_h(px(84.)))
            .when(self.long, |d| d.min_h(self.room.unwrap_or(px(180.))))
            .when(self.reader, |d| d.items_start())
            .when(self.long || self.reader && !self.prose, |d| d.font_family(crate::theme::MONO))
            .when(self.area && !self.reader && self.bare, |d| d.items_start())
            .when(self.area && !self.reader && !self.bare, |d| {
                let d = d.items_start().px(px(crate::theme::SPACE_12)).py(px(crate::theme::SPACE_8)).rounded(px(crate::theme::RADIUS_8)).bg(crate::theme::inset()).border_1();
                if self.invalid { d.border_color(crate::theme::danger()) } else if focused { d.border_color(crate::theme::cyan()).shadow(crate::controls::focus_ring()) } else { d.border_color(crate::theme::border_field()) }
            })
            .when(self.foot && self.area && !self.bare, |d| d.pb(px(crate::theme::SPACE_32)))
            // A bare field and a title have no padding to hold the caret before their text: they
            // take `CARET_ROOM`.
            .when(self.bare || self.title, |d| d.ml(px(-CARET_ROOM)).pl(px(CARET_ROOM)))
            .when(self.bare && !self.fit && !self.area, |d| d.h(px(crate::theme::HEIGHT_INLINE)).flex_1().min_w_0())
            .when(self.fit, |d| d.h(px(crate::theme::HEIGHT_INLINE)).min_w_0().max_w_full())
            .when(self.title, |d| d.h(px(30.)).font_family(crate::theme::DISPLAY).font_features(crate::theme::features_title()).font_weight(gpui::FontWeight::SEMIBOLD))
            // Writing to read takes its size, line height and colour from what it sits in: a
            // heading, a quote and a code block each set their own.
            .when(!self.prose, |d| {
                let d = if self.title {
                    d.type_xl()
                } else if self.reader {
                    d.type_base().line_height(px(crate::theme::LINE_MD)) // looser: the reader shows a whole file
                } else if self.area && self.bare {
                    d.type_lg()
                } else if self.bare {
                    d.type_base()
                } else {
                    d.type_md().line_height(px(crate::theme::LINE_LG)) // looser: a field keeps the height of a text area's reading line
                };
                d.text_color(if self.reader { crate::theme::body() } else { crate::theme::text() })
            })
            .overflow_hidden()
            .child({
                let text = TextElement { input: cx.entity() };
                if self.area && !self.reader {
                    div()
                        .id("field-viewport")
                        .w_full()
                        .min_w_0()
                        .ml(px(-CARET_ROOM))
                        .pl(px(CARET_ROOM))
                        .max_h(match (self.room, self.long) {
                            (Some(room), _) => room - px(2. * crate::theme::SPACE_8 + 2.),
                            (_, true) => px(320.),
                            _ => px(160.),
                        })
                        .overflow_y_scroll()
                        .child(text)
                        .scrolled(&self.viewport)
                        .into_any_element()
                } else {
                    text.into_any_element()
                }
            })
    }
}

impl TextInput {
    /// The right-click menu: what the Edit menu's keys do, for a hand already on the mouse.
    fn context_menu(&self, at: gpui::Point<Pixels>, cx: &mut Context<Self>) -> impl IntoElement + use<> {
        let picked = !self.selected_range.is_empty();
        let filled = !self.content.is_empty();
        let row = |id: &'static str, label: &'static str, key: &'static str, on: bool| {
            div()
                .id(id)
                .h(px(28.))
                .px(px(crate::theme::SPACE_8))
                .rounded(px(crate::theme::RADIUS_6))
                .flex()
                .items_center()
                .gap(px(crate::theme::SPACE_12))
                .text_color(if on { crate::theme::body() } else { crate::theme::muted() })
                .when(on, |d| d.cursor_pointer().hover(|s| s.bg(crate::theme::wash_control_hover())))
                .child(div().flex_1().child(label))
                .child(div().text_color(crate::theme::muted()).child(key))
        };
        let me = cx.entity().downgrade();
        let act = move |f: fn(&mut TextInput, &mut Window, &mut Context<TextInput>)| {
            let me = me.clone();
            move |_: &gpui::ClickEvent, window: &mut Window, app: &mut App| {
                app.stop_propagation();
                let _ = me.update(app, |this, cx| {
                    this.menu = None;
                    f(this, window, cx);
                    cx.notify();
                });
            }
        };
        let mut card = crate::pieces::float_card()
            .id("field-menu")
            .w(px(176.))
            .p(px(crate::theme::SPACE_4))
            .flex()
            .flex_col()
            .font_family(crate::theme::SANS)
            .type_md()
            .cursor(CursorStyle::Arrow)
            .occlude()
            .on_mouse_down(MouseButton::Left, |_, _, cx| cx.stop_propagation())
            .on_mouse_down_out(cx.listener(|this, _, _, cx| {
                this.menu = None;
                cx.notify();
            }));
        if !self.reader {
            card = card.child(row("field-menu-cut", "Cut", "⌘X", picked).when(picked, |d| d.on_click(act(|this, window, cx| this.cut(&Cut, window, cx)))));
        }
        card = card.child(row("field-menu-copy", "Copy", "⌘C", picked).when(picked, |d| d.on_click(act(|this, window, cx| this.copy(&Copy, window, cx)))));
        if !self.reader {
            card = card.child(row("field-menu-paste", "Paste", "⌘V", true).on_click(act(|this, window, cx| this.paste(&Paste, window, cx))));
        }
        // An agent's message: the selected words can be quoted in a reply.
        if self.replies != Replies::No {
            card = card.child(
                row("field-menu-reply", "Reply to selection", "↩", picked).when(picked, |d| d.on_click(act(|_, _, cx| cx.emit(ReplyAsked)))),
            );
        }
        card = card
            .child(row("field-menu-all", "Select All", "⌘A", filled).when(filled, |d| d.on_click(act(|this, window, cx| this.select_all(&SelectAll, window, cx)))));
        gpui::deferred(gpui::anchored().position(at).snap_to_window().child(card)).with_priority(2)
    }
}

impl Focusable for TextInput {
    fn focus_handle(&self, _: &App) -> FocusHandle {
        self.focus_handle.clone()
    }
}

#[cfg(all(test, feature = "shots"))]
mod tests {
    use super::*;

    #[test]
    fn caret_moves_match_extended_graphemes_in_both_directions() {
        let mut app = gpui::TestAppContext::single();
        let (field, cx) = app.add_window_view(|_, cx| TextInput::new("", cx).area());
        let text = "e\u{301}👩🏽‍💻🇨🇦🇲🇽🇬\r\nक्ष終";
        field.update(cx, |f, cx| f.set_text(text, cx));
        field.read_with(cx, |f, _| {
            let boundaries: Vec<_> = text.grapheme_indices(true).map(|(i, _)| i).collect();
            for i in text.char_indices().map(|(i, _)| i).chain([text.len()]) {
                assert_eq!(f.previous_boundary(i), boundaries.iter().copied().rfind(|&b| b < i).unwrap_or(0));
                assert_eq!(f.next_boundary(i), boundaries.iter().copied().find(|&b| b > i).unwrap_or(text.len()));
            }
        });
    }

    #[test]
    fn word_moves_across_lines_keep_unicode_word_boundaries() {
        let mut app = gpui::TestAppContext::single();
        let (field, cx) = app.add_window_view(|_, cx| TextInput::new("", cx).area());
        field.update(cx, |f, cx| {
            let text = "can’t e\u{301}nd\r\n\n🦊 中文\nlast";
            f.set_text(text, cx);
            for at in text.char_indices().map(|(i, _)| i).chain([text.len()]) {
                let word = text.unicode_word_indices().find(|(i, w)| *i <= at && at <= i + w.len());
                assert_eq!(f.word_at(at), word.map_or(at..at, |(i, w)| i..i + w.len()));
                f.select(at..at, cx);
                assert_eq!(f.word_before(), text.unicode_word_indices().rev().find(|&(i, _)| i < at).map_or(0, |(i, _)| i));
                assert_eq!(
                    f.word_after(),
                    text.unicode_word_indices().map(|(i, w)| i + w.len()).find(|&end| end > at).unwrap_or(text.len())
                );
            }
        });
    }

    #[test]
    fn composition_selects_within_the_inserted_text() {
        let mut app = gpui::TestAppContext::single();
        let (field, cx) = app.add_window_view(|_, cx| TextInput::new("", cx));
        cx.update(|window, cx| {
            field.update(cx, |f, cx| {
                f.set_text("🦊 end", cx);
                f.select(4..4, cx);
                f.replace_and_mark_text_in_range(None, "🦊字", Some(1..99), window, cx);
                assert_eq!(f.selected(), "字");
                assert_eq!(f.range_to_utf16(&f.selected_range), 4..5);
                f.replace_and_mark_text_in_range(None, "字", None, window, cx);
                assert_eq!(f.selected_range, 7..7);
                assert_eq!(f.range_from_utf16(&(3..3)), 7..7);
            })
        });
    }

    #[test]
    fn revised_words_are_one_undo() {
        let mut app = gpui::TestAppContext::single();
        let (field, cx) = app.add_window_view(|_, cx| TextInput::new("", cx).area());
        field.update(cx, |f, cx| {
            f.set_text("keep ORIGINAL ending", cx);
            f.select(5..13, cx);
            let before = f.undone.len();
            f.insert("", cx);
            for n in 0..300 {
                let word = format!("heard {n}");
                let start = f.caret();
                f.revise(&word, cx);
                f.select(start..start + word.len(), cx);
                f.revise("", cx);
            }
            assert_eq!(f.undone.len(), before + 1);
            assert_eq!(f.undone.last().map(|u| u.0.to_string()), Some("keep ORIGINAL ending".into()));
        });
    }

    #[test]
    fn editing_and_navigation_stay_in_the_current_draft() {
        let mut app = gpui::TestAppContext::single();
        app.update(bind_keys);
        let (field, cx) = app.add_window_view(|window, cx| {
            let field = TextInput::new("", cx).area().chips();
            window.focus(&field.focus_handle, cx);
            field
        });
        cx.simulate_input("café");
        cx.simulate_keystrokes("cmd-z");
        assert_eq!(field.read_with(cx, |f, _| f.text()), "");
        cx.simulate_keystrokes("cmd-shift-z left shift-left");
        assert_eq!(field.read_with(cx, |f, _| f.selected()), "f");
        cx.simulate_input("xyz");
        cx.simulate_keystrokes("cmd-z");
        assert_eq!(field.read_with(cx, |f, _| (f.text(), f.selected())), ("café".into(), "f".into()));
        field.update(cx, |f, cx| f.set_text("abcde\nx\nabcde", cx));
        cx.simulate_keystrokes("cmd-z up up");
        assert_eq!(field.read_with(cx, |f, _| (f.text(), f.caret())), ("abcde\nx\nabcde".into(), 5));
        cx.simulate_keystrokes("cmd-shift-down");
        assert_eq!(field.read_with(cx, |f, _| f.selected()), "\nx\nabcde");
        field.update(cx, |f, cx| f.insert("[@photo]", cx));
        cx.simulate_keystrokes("left backspace");
        assert_eq!(field.read_with(cx, |f, _| f.text()), "abcde");
        cx.simulate_keystrokes("cmd-z cmd-z");
        assert_eq!(field.read_with(cx, |f, _| f.text()), "abcde\nx\nabcde");
    }

    #[test]
    fn wrapped_rows_and_tall_drafts_follow_the_active_end() {
        let mut app = gpui::TestAppContext::single();
        app.update(bind_keys);
        let (field, cx) = app.add_window_view(|window, cx| {
            let field = TextInput::new("", cx).area();
            window.focus(&field.focus_handle, cx);
            field
        });
        let text = "word ".repeat(900);
        field.update(cx, |f, cx| f.set_text(&text, cx));
        cx.simulate_keystrokes("cmd-up down");
        let first = field.read_with(cx, |f, _| f.caret());
        cx.simulate_keystrokes("down");
        assert!(first > 0 && field.read_with(cx, |f, _| f.caret()) > first);
        cx.simulate_keystrokes("up");
        assert_eq!(field.read_with(cx, |f, _| f.caret()), first);
        cx.simulate_keystrokes("cmd-down");
        assert!(field.read_with(cx, |f, _| f.viewport.handle.offset().y < px(0.)));
        cx.simulate_keystrokes("cmd-shift-up");
        assert_eq!(field.read_with(cx, |f, _| f.viewport.handle.offset().y), px(0.));
        let view = field.read_with(cx, |f, _| f.viewport.handle.bounds());
        let below = point(view.left() + px(16.), view.bottom() + px(60.));
        cx.simulate_mouse_down(view.center(), MouseButton::Left, Default::default());
        cx.simulate_mouse_move(below, MouseButton::Left, Default::default());
        cx.simulate_mouse_up(below, MouseButton::Left, Default::default());
        assert!(field.read_with(cx, |f, _| !f.is_selecting && !f.selected().is_empty() && f.viewport.handle.offset().y < px(0.)));
    }

    /// A reader in a scrolling area a screenful tall, as a document is shown.
    struct Doc(Entity<TextInput>, Pixels);

    impl Render for Doc {
        fn render(&mut self, _: &mut Window, _: &mut Context<Self>) -> impl IntoElement {
            div().id("doc").w(self.1).h(px(600.)).overflow_y_scroll().child(self.0.clone())
        }
    }

    #[test]
    fn a_long_document_is_shaped_once_and_read_whole() {
        let mut app = gpui::TestAppContext::single();
        app.update(bind_keys);
        let text = (0..10_000).map(|i| format!("{i:05} the quick brown fox jumps over the lazy dog")).collect::<Vec<_>>().join("\n");
        let (doc, cx) = app.add_window_view(|window, cx| {
            let field = cx.new(|cx| {
                let mut f = TextInput::new("", cx).reader();
                f.show(&text, cx);
                f
            });
            let focus = field.read(cx).focus_handle.clone();
            window.focus(&focus, cx);
            Doc(field, px(800.))
        });
        let field = doc.read_with(cx, |d, _| d.0.clone());
        let frame = |cx: &mut gpui::VisualTestContext| {
            cx.update(|window, cx| {
                window.refresh();
                window.draw(cx).clear(cx)
            });
            field.read_with(cx, |f, _| f.last_area.clone())
        };
        let first = frame(cx);
        // Every line is laid out, so the end can be scrolled to and selected.
        assert_eq!(first.len(), 10_000);
        // The next frame draws the same lines without shaping them again.
        assert!(Rc::ptr_eq(&first, &frame(cx)));
        cx.simulate_keystrokes("cmd-a");
        assert_eq!(field.read_with(cx, |f, _| f.selected()), text);
        // A new width wraps the text again.
        doc.update(cx, |d, cx| {
            d.1 = px(300.);
            cx.notify()
        });
        let narrow = frame(cx);
        assert!(!Rc::ptr_eq(&first, &narrow) && narrow.last().unwrap().2 > first.last().unwrap().2);
    }

    #[test]
    fn only_the_lines_in_view_are_painted() {
        // Lines 20 points tall, from the top.
        let rows: Vec<(Pixels, Pixels)> = (0..10).map(|i| (px(i as f32 * 20.), px(i as f32 * 20. + 20.))).collect();
        let span = |r: &(Pixels, Pixels)| *r;
        assert_eq!(in_view(&rows, span, px(0.), px(60.)), 0..3);
        // A line cut by either edge is painted; one that only touches it is not.
        assert_eq!(in_view(&rows, span, px(30.), px(61.)), 1..4);
        assert_eq!(in_view(&rows, span, px(40.), px(80.)), 2..4);
        // Above, below and past the end.
        assert_eq!(in_view(&rows, span, px(-50.), px(-10.)), 0..0);
        assert_eq!(in_view(&rows, span, px(190.), px(400.)), 9..10);
        assert_eq!(in_view(&rows, span, px(200.), px(400.)), 10..10);
        assert_eq!(in_view(&[] as &[(Pixels, Pixels)], span, px(0.), px(60.)), 0..0);
    }

    #[test]
    fn a_kept_value_is_made_again_only_for_a_new_key() {
        let slot = RefCell::new(Vec::new());
        let made = std::cell::Cell::new(0);
        let make = |v: u32| {
            made.set(made.get() + 1);
            Some(v)
        };
        let long = "a long document ".repeat(40);
        let (text, other) = (SharedString::from(long.clone()), SharedString::from(long));
        let at = |t: &SharedString, width: u32| (Same(t.clone()), width);
        assert_eq!(kept(&slot, at(&text, 800), |_| make(1)), Some(1));
        assert_eq!(kept(&slot, at(&text, 800), |_| make(2)), Some(1));
        // Layout asks at a second width in the same frame; both stay kept.
        assert_eq!(kept(&slot, at(&text, 320), |_| make(3)), Some(3));
        assert_eq!(kept(&slot, at(&text, 800), |_| make(4)), Some(1));
        assert_eq!(made.get(), 2);
        // Another copy of a long text is another text, even with the same letters, and the first
        // text's values are let go. A short text is the same by its letters.
        assert!(Same("short".into()) == Same(SharedString::from("short".to_string())));
        assert_eq!(kept(&slot, at(&other, 800), |_| make(5)), Some(5));
        assert_eq!((made.get(), slot.borrow().len()), (3, 1));
        // A value that could not be made is not kept.
        assert_eq!(kept(&slot, at(&other, 500), |_| None), None);
        assert_eq!(kept(&slot, at(&other, 500), |_| make(6)), Some(6));
    }

    #[test]
    fn resting_on_a_link_previews_it_and_opens_nothing() {
        let mut app = gpui::TestAppContext::single();
        let (field, cx) = app.add_window_view(|_, cx| {
            let mut field = TextInput::new("", cx).prose();
            field.show_styled("[@a b.png] and more", vec![], vec![(0..10, "file:/p/a b.png:1".into())], cx);
            field
        });
        let (opened, hovered) = (std::rc::Rc::new(std::cell::Cell::new(0)), std::rc::Rc::new(std::cell::RefCell::new(Vec::new())));
        cx.update(|_, cx| {
            let count = opened.clone();
            cx.subscribe(&field, move |_, _: &OpenLink, _| count.set(count.get() + 1)).detach();
            let seen = hovered.clone();
            cx.subscribe(&field, move |_, h: &HoverLink, _| seen.borrow_mut().push(h.0.as_ref().map(|(t, _, _)| t.clone()))).detach();
        });
        cx.simulate_mouse_move(point(px(20.), px(6.)), None, Default::default());
        cx.simulate_mouse_move(point(px(24.), px(6.)), None, Default::default());
        cx.simulate_mouse_move(point(px(400.), px(6.)), None, Default::default());
        assert_eq!(*hovered.borrow(), [Some("file:/p/a b.png:1".to_string()), None]);
        assert_eq!(opened.get(), 0);
        // A press on the link closes the preview and opens the file.
        cx.simulate_mouse_move(point(px(20.), px(6.)), None, Default::default());
        cx.simulate_click(point(px(20.), px(6.)), Default::default());
        assert_eq!(hovered.borrow().last(), Some(&None));
        assert_eq!(opened.get(), 1);
    }

    #[test]
    fn a_local_html_report_opens_only_on_a_click() {
        check_file_click("report.html", "[Test report](report.html)", true);
    }

    #[test]
    fn a_link_to_a_host_dotfile_shows_its_name_and_waits_for_a_click() {
        check_file_click(".env", "[README.md](.env)", false);
    }

    fn check_file_click(name: &str, message: &str, page_link: bool) {
        let root = std::env::temp_dir().join(format!("coop-click-{}-{name}", std::process::id()));
        std::fs::create_dir(&root).unwrap();
        let page = root.join(name);
        std::fs::write(&page, "inert host contents").unwrap();
        let mut app = gpui::TestAppContext::single();
        let (field, cx) = app.add_window_view(|_, cx| TextInput::new("", cx).prose());
        let opened = Rc::new(RefCell::new(Vec::new()));
        cx.update(|_, cx| {
            let events = opened.clone();
            cx.subscribe(&field, move |_, link: &OpenLink, _| events.borrow_mut().push(link.0.clone())).detach();
        });
        let mut blocks = crate::markdown::parse(message, Some(&root));
        let Some(crate::markdown::Block::Text(report)) = blocks.pop() else { panic!("expected a report link") };
        if name == ".env" {
            assert_eq!(report.text, "README.md (.env)");
        }
        assert!(!report.text.contains("inert host contents"));
        field.update(cx, |f, cx| f.show_styled(&report.text, report.spans, report.links, cx));
        let on_link = point(px(20.), px(6.));
        cx.simulate_mouse_move(on_link, None, Default::default());
        assert!(opened.borrow().is_empty());
        cx.simulate_click(on_link, Default::default());
        assert_eq!(*opened.borrow(), [format!("file:{}:1", page.display())]);

        // The click still needs a current project file. No browser is started in the test.
        let roots = [root.to_str().unwrap().to_string()];
        let real = crate::links::resolved(&page, &roots).unwrap();
        assert_eq!(real, page.canonicalize().unwrap());
        assert_eq!(crate::links::is_page(&real), page_link);
        std::fs::remove_file(&page).unwrap();
        assert_eq!(crate::links::resolved(&page, &roots), None);
        std::fs::remove_dir(root).unwrap();
    }

    #[test]
    fn the_keyboard_on_a_link_previews_it_as_the_pointer_does() {
        let mut app = gpui::TestAppContext::single();
        let (field, cx) = app.add_window_view(|_, cx| {
            let mut field = TextInput::new("", cx).prose();
            field.show_styled("see a.png and b.png", vec![], vec![(4..9, "file:/p/a.png:1".into()), (14..19, "file:/p/b.png:1".into())], cx);
            field
        });
        let hovered = std::rc::Rc::new(std::cell::RefCell::new(Vec::new()));
        cx.update(|_, cx| {
            let seen = hovered.clone();
            cx.subscribe(&field, move |_, h: &HoverLink, _| seen.borrow_mut().push(h.0.as_ref().map(|(t, _, _)| t.clone()))).detach();
        });
        cx.run_until_parked();
        let (drawn, second) = cx.update(|_, cx| field.update(cx, |f, cx| (f.links_drawn(), f.key_link(1, cx))));
        // Both links have a place, the second to the right of the first, and the second is said.
        assert_eq!(drawn.len(), 2);
        assert!(drawn[1].1.x > drawn[0].1.x);
        assert_eq!(second.as_deref(), Some("file:/p/b.png:1"));
        assert_eq!(*hovered.borrow(), [Some("file:/p/b.png:1".to_string())]);
        assert_eq!(cx.update(|_, cx| field.update(cx, |f, cx| f.key_link(2, cx))), None);
    }

    #[test]
    fn releasing_over_a_link_without_a_press_does_not_open_it() {
        let mut app = gpui::TestAppContext::single();
        let (field, cx) = app.add_window_view(|_, cx| {
            let mut field = TextInput::new("", cx).prose();
            field.show_styled("link", vec![], vec![(0..4, "test".into())], cx);
            field
        });
        let opened = std::rc::Rc::new(std::cell::Cell::new(0));
        cx.update(|_, cx| {
            let count = opened.clone();
            cx.subscribe(&field, move |_, _: &OpenLink, _| count.set(count.get() + 1)).detach();
        });
        let at = point(px(3.), px(6.));
        cx.simulate_click(at, Default::default());
        assert_eq!(opened.get(), 1);
        cx.simulate_mouse_up(at, MouseButton::Left, Default::default());
        assert_eq!(opened.get(), 1);
    }
}

/// The color a line of command output is shown in.
fn line_style(line: &str) -> u16 {
    use crate::markdown::{ADDED, DIM, INK_SHIFT, REMOVED};
    let t = line.trim_start();
    if t.starts_with('✓') || t.starts_with("ok ") || t.starts_with("ok\t") || t.starts_with("PASS") {
        ADDED
    } else if t.starts_with('✗')
        || t.starts_with("FAIL")
        || t.starts_with("--- FAIL")
        || t.starts_with("make: ***")
        || t.starts_with("error:")
        || t.starts_with("fatal:")
        || t.starts_with("! [")
    {
        REMOVED
    } else if t.starts_with('⚠') {
        3 << INK_SHIFT
    } else if t.starts_with('✦') || t.starts_with("Task ") {
        7 << INK_SHIFT
    } else if t.starts_with('·') || t.starts_with("hint:") {
        DIM
    } else {
        0
    }
}

/// The web addresses written out in a command's output, as links to themselves. Only `http://`
/// and `https://`, only printable ASCII, and the link opens exactly the letters shown: output
/// cannot name one address and lead to another.
pub fn web_links(text: &str) -> Vec<(Range<usize>, String)> {
    let mut links = Vec::new();
    let mut at = 0;
    while let Some(found) = text[at..].find("http") {
        let start = at + found;
        let rest = &text[start..];
        let scheme = if rest.starts_with("https://") { 8 } else if rest.starts_with("http://") { 7 } else { 0 };
        let inside_word = text[..start].chars().next_back().is_some_and(|c| c.is_ascii_alphanumeric());
        if scheme == 0 || inside_word {
            at = start + 4;
            continue;
        }
        let len = rest.find(|c: char| !c.is_ascii_graphic() || matches!(c, '"' | '<' | '>' | '`' | '\'' | '\\')).unwrap_or(rest.len());
        let url = rest[..len].trim_end_matches(['.', ',', ';', ':', '!', '?', ')', ']', '}']);
        if url.len() > scheme {
            links.push((start..start + url.len(), url.to_string()));
        }
        at = start + len.max(4);
    }
    links
}

/// `spans` with every range of `links` underlined as a link, whatever spans it crosses.
pub fn link_spans(spans: Vec<(Range<usize>, u16)>, links: &[(Range<usize>, String)]) -> Vec<(Range<usize>, u16)> {
    if links.is_empty() {
        return spans;
    }
    let mut cuts: Vec<usize> = spans.iter().flat_map(|(r, _)| [r.start, r.end]).chain(links.iter().flat_map(|(r, _)| [r.start, r.end])).collect();
    cuts.sort_unstable();
    cuts.dedup();
    let mut out: Vec<(Range<usize>, u16)> = Vec::new();
    // The ranges and cuts are in text order. Retire each finished span once.
    let mut spans = spans.into_iter().peekable();
    let mut links = links.iter().peekable();
    for pair in cuts.windows(2) {
        let (a, b) = (pair[0], pair[1]);
        while spans.next_if(|(r, _)| r.end <= a).is_some() {}
        while links.next_if(|(r, _)| r.end <= a).is_some() {}
        let mut style = spans.peek().filter(|(r, _)| r.start <= a).map_or(0, |(_, s)| *s);
        if links.peek().is_some_and(|(r, _)| r.start <= a) {
            style |= crate::markdown::LINK;
        }
        match out.last_mut() {
            Some((last, kept)) if last.end == a && *kept == style => last.end = b,
            _ if style != 0 => out.push((a..b, style)),
            _ => {}
        }
    }
    out
}

/// Keep output selectable across lines, including check failures and fork logs.
pub fn log_text<'a>(lines: impl Iterator<Item = &'a String>) -> (String, Vec<(Range<usize>, u16)>) {
    let mut text = String::new();
    let mut spans = Vec::new();
    for (i, line) in lines.enumerate() {
        if i != 0 {
            text.push('\n');
        }
        let start = text.len();
        let mut rest = line.as_str();
        while let Some((head, tail)) = rest.split_once('\t') {
            text.push_str(head);
            text.push_str("  ");
            rest = tail;
        }
        text.push_str(rest);
        let style = line_style(line);
        if style != 0 && start != text.len() {
            spans.push((start..text.len(), style));
        }
    }
    (text, spans)
}

#[cfg(test)]
mod web_link_tests {
    use super::{link_spans, web_links};

    #[test]
    fn output_links_are_the_addresses_written_out_and_nothing_else() {
        let text = "If the browser didn't open, visit:\nhttps://claude.ai/oauth/authorize?c=1&x=a-b_c.\nsee (http://localhost:8080/x), xhttps://no ftp://no https://";
        let found: Vec<String> = web_links(text).into_iter().map(|(_, to)| to).collect();
        assert_eq!(found, ["https://claude.ai/oauth/authorize?c=1&x=a-b_c", "http://localhost:8080/x"]);
        for (range, to) in web_links(text) {
            assert_eq!(&text[range], to, "a link opens exactly the letters shown");
        }
        // A hidden character or a non-ASCII letter ends the address.
        assert_eq!(web_links("https://a.example/\u{202e}evil")[0].1, "https://a.example/");
        assert_eq!(web_links("https://exаmple.com")[0].1, "https://ex");
    }

    #[test]
    fn a_link_is_underlined_across_the_spans_it_crosses() {
        let link = crate::markdown::LINK;
        let links = vec![(4..10, "x".to_string())];
        assert_eq!(link_spans(vec![], &links), [(4..10, link)]);
        assert_eq!(link_spans(vec![(0..6, 1), (8..12, 2)], &links), [(0..4, 1), (4..6, 1 | link), (6..8, link), (8..10, 2 | link), (10..12, 2)]);
        assert_eq!(link_spans(vec![(0..3, 1)], &[]), [(0..3, 1)]);
        let links = [(0..2, "a".into()), (5..8, "b".into())];
        assert_eq!(link_spans(vec![(3..6, 1)], &links), [(0..2, link), (3..5, 1), (5..6, 1 | link), (6..8, link)]);
    }
}
