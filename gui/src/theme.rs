//! co:op's colors and type, from brand/DESIGN.md: near-black matte surfaces,
//! amber for the primary action, cyan for the workspace boundary and links,
//! and status colors that always come with a word.

use std::borrow::Cow;
use std::sync::{Arc, LazyLock};

use gpui::{AssetSource, FontFeatures, Hsla, SharedString, rgb};

/// Every text but the two below.
pub const SANS: &str = "Inter";
/// Titles at TEXT_XL and larger (a page, a side panel, a dialog) and the figures on tiles, always
/// SEMIBOLD, through `controls::title_xl`, `controls::title_page`, `header_text` and `figure`. The
/// cut is drawn tighter than the text cut: it stands in for the brand's tighter heading tracking,
/// which GPUI cannot set.
pub const DISPLAY: &str = "Inter Display";
/// What a person copies or types exactly: hashes, paths, branch names, host names and addresses,
/// container and task ids, commands, code, diffs and console output; never a word or a sentence of
/// the app's. Always NORMAL weight, through `pieces::mono` or `controls::short_id` in a line. It is
/// one step smaller than the line it sits in, so its letters match the line's height.
pub const MONO: &str = "Menlo";
/// The system's face, only for an emphasized run in a field: Inter ships no italic, and a run in
/// a field can change its face where a highlight cannot.
pub const SYSTEM: &str = ".SystemUIFont";

fn hex(v: u32) -> Hsla {
    rgb(v).into()
}

pub fn bg() -> Hsla {
    hex(0x0E1014)
}
pub fn rail() -> Hsla {
    hex(0x0B0D11)
}
pub fn surface() -> Hsla {
    hex(0x15191F)
}
pub fn raised() -> Hsla {
    hex(0x1C222B)
}
pub fn inset() -> Hsla {
    hex(0x0A0C10)
}
pub fn text() -> Hsla {
    hex(0xECE7DE)
}
pub fn body() -> Hsla {
    hex(0xBEC5CE)
}
pub fn muted() -> Hsla {
    hex(0x9AA2AF)
}
pub fn amber() -> Hsla {
    hex(0xE6A95C)
}
pub fn amber_hover() -> Hsla {
    hex(0xF0B872)
}
/// The amber button while it is pressed: about 8% darker, so it reads as pushed in.
pub fn amber_pressed() -> Hsla {
    hex(0xD39B54)
}
pub fn cyan() -> Hsla {
    hex(0x62D3F0)
}
/// Work in progress: a running agent, loop, check or task, and every pulse. Green is kept for
/// what is finished or healthy.
pub fn working() -> Hsla {
    cyan()
}
pub fn success() -> Hsla {
    hex(0x36E6A5)
}
pub fn warning() -> Hsla {
    hex(0xFCD34D)
}
/// Waits for the person: a blocked task, a decision, a sign-in, an approval, a fork to review.
/// The brand's "needs attention" yellow; amber is kept for the main button and the selected tab.
pub fn attention() -> Hsla {
    warning()
}
pub fn danger() -> Hsla {
    hex(0xFDA4AF)
}
/// A danger button under the pointer: lighter, as the amber button lightens.
pub fn danger_hover() -> Hsla {
    hex(0xFEB8C1)
}
/// A danger button while it is pressed: about 8% darker, as the amber button darkens.
pub fn danger_pressed() -> Hsla {
    hex(0xE997A1)
}
pub fn on_accent() -> Hsla {
    hex(0x0E1014)
}
/// The outline around each place two compared screenshots differ: a color no screenshot of
/// the app itself uses.
pub fn diff_mark() -> Hsla {
    hex(0xFF2E88)
}

/// White at a low alpha: the ring around a surface and the rules between rows.
pub fn white(alpha: f32) -> Hsla {
    Hsla { h: 0.0, s: 0.0, l: 1.0, a: alpha }
}
pub fn ring() -> Hsla {
    white(0.08)
}
pub fn rule() -> Hsla {
    white(0.06)
}

pub fn alpha(c: Hsla, a: f32) -> Hsla {
    Hsla { a, ..c }
}

// White washes and borders: the few steps every surface picks from.
/// A row or a quiet control under the pointer.
pub fn wash_hover() -> Hsla {
    white(0.04)
}
/// An area a file held over it will take when let go.
pub fn wash_drop() -> Hsla {
    alpha(cyan(), 0.07)
}
/// The fill of a secondary button or a tag.
pub fn fill_control() -> Hsla {
    white(0.06)
}
/// The fill of the chosen segment, tab or menu row.
pub fn wash_selected() -> Hsla {
    white(0.07)
}
// What is chosen looks one way on every page:
// - a chosen row or card: the `raised()` fill and a 1-point `border_selected()` in the same
//   bounds, no colored frame (`controls::selected_row`);
// - a chosen filter or option chip, and a ticked checkbox: cyan (`controls::toggle_chip`);
// - never amber: amber is the main button's fill and the selected tab's underline.
/// The border of a chosen row or card.
pub fn border_selected() -> Hsla {
    white(0.22)
}
/// A filled control under the pointer.
pub fn wash_control_hover() -> Hsla {
    white(0.10)
}
/// A small glyph button under the pointer, or a press.
pub fn wash_pressed() -> Hsla {
    white(0.14)
}
pub fn border_control() -> Hsla {
    white(0.10)
}
/// The edge of a card, tile or drop zone under the pointer: the chosen card's edge, so the
/// pointer previews the press.
pub fn border_hover() -> Hsla {
    white(0.22)
}
/// The dashed edge of what is only outlined: a draft, a drop zone, an empty column, a host
/// nothing has used yet.
pub fn border_outline() -> Hsla {
    white(0.16)
}
/// Menus, tooltips and the segmented frame: anything that floats or groups.
pub fn border_float() -> Hsla {
    white(0.14)
}
/// The edge of a checkbox or a radio button.
pub fn border_input() -> Hsla {
    white(0.25)
}
/// The resting edge of a text field on the `inset()` fill, and of a form's picker drawn as one (a
/// field on the `wash_hover()` fill rests on `ring()`, as `search_field`). Cyan takes its place
/// while the field has the keyboard.
pub fn border_field() -> Hsla {
    white(0.14)
}
/// Secondary text and icons quieter than `muted()`: counts, timers, axis labels, line numbers.
/// Still 4.5:1 on every surface up to `raised()`, so text in it can be read.
pub fn faint() -> Hsla {
    alpha(muted(), 0.85)
}
// The only values below 4.5:1: a disabled control's words, and decoration that is not read.
/// The words of a control that cannot be pressed now.
pub fn text_disabled() -> Hsla {
    white(0.36)
}
/// The mark of a step not reached yet, an item not ticked, or something at rest: an open ring,
/// an empty box, an idle glyph. Decoration, not read as text.
pub fn glyph_idle() -> Hsla {
    white(0.32)
}
/// Stands in for what is still loading, and the dot between facts.
pub fn placeholder() -> Hsla {
    white(0.22)
}

// A status color as a tint: the box behind it, its edge, and a chip.
pub fn tint_bg(c: Hsla) -> Hsla {
    alpha(c, 0.07)
}
pub fn tint_border(c: Hsla) -> Hsla {
    alpha(c, 0.28)
}
pub fn tint_chip(c: Hsla) -> Hsla {
    alpha(c, 0.12)
}

/// Terminal blue and magenta, which the brand colors do not cover.
pub fn ansi_blue() -> Hsla {
    gpui::hsla(0.60, 0.78, 0.72, 1.0)
}
pub fn ansi_magenta() -> Hsla {
    gpui::hsla(0.82, 0.62, 0.74, 1.0)
}
/// The page dimmed behind a panel or a question that covers it.
pub fn scrim() -> Hsla {
    alpha(bg(), 0.72)
}
/// The shadow under anything that floats: tooltips, toasts, menus, cards.
pub fn shadow_float() -> Vec<gpui::BoxShadow> {
    use gpui::px;
    vec![gpui::BoxShadow::new(px(0.), px(8.), gpui::black().opacity(0.5)).blur_radius(px(24.))]
}

// Sizes, in points. A view takes these names, never a number: `px(theme::SPACE_8)`.
// `theme::tests` fails on a literal off these scales in a file it checks.

/// Text sizes, smallest first. The line heights that go with them follow.
pub const TEXT_MARK: f32 = 10.; // a keycap, and the count that hangs under a list row's pull or push icon
pub const TEXT_XS: f32 = 11.5; // chips, tags, counts, axis labels
pub const TEXT_SM: f32 = 12.; // meta lines, section labels
pub const TEXT_BASE: f32 = 12.5; // body, controls, tooltips, notices
pub const TEXT_MD: f32 = 13.; // menu rows, rows in a dense list, fields
pub const TEXT_LG: f32 = 13.5; // panel headings, empty-state titles, card titles, reading text
pub const TEXT_XL: f32 = 17.; // side-panel and dialog titles in DISPLAY; the breadcrumb in SANS
pub const TEXT_TITLE: f32 = 22.; // page titles, in DISPLAY
pub const TEXT_FIGURE: f32 = 30.; // the figure on a tile, in DISPLAY
/// Line heights, one per text size above, set with it through `Typeset`, never alone and never as a
/// fraction of the size. A title that wraps in a narrow card may take the next tighter one, and
/// reading text, code or a log over several lines the next looser one; the line that does so says
/// why in a comment (`// tighter:`, `// looser:`, `// shares` the line box of what is beside it).
pub const LINE_MARK: f32 = 12.; // TEXT_MARK
pub const LINE_XS: f32 = 16.; // TEXT_XS
pub const LINE_SM: f32 = 17.; // TEXT_SM
pub const LINE_BASE: f32 = 18.; // TEXT_BASE
pub const LINE_MD: f32 = 19.; // TEXT_MD
pub const LINE_LG: f32 = 20.; // TEXT_LG
pub const LINE_READ: f32 = 21.; // TEXT_LG as reading text: an agent's message, a paragraph
pub const LINE_XL: f32 = 24.; // TEXT_XL
pub const LINE_TITLE: f32 = 28.; // TEXT_TITLE
pub const LINE_FIGURE: f32 = 36.; // TEXT_FIGURE

/// Twice the distance from the middle of a line to its baseline, for text of `size`: ascent minus
/// descent, from the shipped Inter files' and Menlo's own metrics (every Inter cut has the same).
/// GPUI centers a line's glyphs in its line box, so a first baseline sits (line + span) / 2 below
/// the box's top and (line − span) / 2 above its bottom.
pub fn baseline_span(family: &str, size: f32) -> f32 {
    size * if family == MONO { (1901. - 483.) / 2048. } else { (1984. - 494.) / 2048. }
}

/// The line height that puts text of `size` in `family` on the first baseline of `with` (family,
/// size, line height) beside it, in a row set `items_start`. GPUI's text reports no baseline, so
/// `items_baseline` lines up box bottoms, which is the last line of a wrapped text: two sizes or
/// families on one row share a baseline only through their line heights.
pub fn line_beside(family: &str, size: f32, with: (&str, f32, f32)) -> f32 {
    let (other, other_size, other_line) = with;
    other_line + baseline_span(other, other_size) - baseline_span(family, size)
}

/// The longest line of reading text: about 80 characters of TEXT_LG Inter (6.5 points each on
/// average, measured on a picture of an agent's message). Paragraphs, headings, lists and quotes
/// stop there; code blocks and tables may run wider.
pub const MEASURE: f32 = 520.;

/// Gaps, padding and margins. 1 is for hairlines only.
pub const SPACE_1: f32 = 1.;
pub const SPACE_2: f32 = 2.;
pub const SPACE_4: f32 = 4.;
pub const SPACE_6: f32 = 6.;
pub const SPACE_8: f32 = 8.;
pub const SPACE_12: f32 = 12.;
pub const SPACE_16: f32 = 16.;
pub const SPACE_20: f32 = 20.;
pub const SPACE_24: f32 = 24.;
pub const SPACE_28: f32 = 28.;
pub const SPACE_32: f32 = 32.;
/// The space between a page's edge and its content.
pub const PAGE_GUTTER: f32 = SPACE_28;
/// The inside padding of every page-level card drawn with `ui::panel()`.
pub const PAD_CARD: f32 = SPACE_16;

/// Corner radii; a pill or a dot is `rounded_full()`.
pub const RADIUS_2: f32 = 2.; // bars, meters, tiny squares
pub const RADIUS_4: f32 = 4.; // checkbox, keycap, inner chips
pub const RADIUS_6: f32 = 6.; // chip, tag, menu row, small controls
pub const RADIUS_8: f32 = 8.; // controls
pub const RADIUS_10: f32 = 10.; // floating cards, notices
pub const RADIUS_12: f32 = 12.; // panels
/// The inside corner of a part that sits in an 8 frame with a 1-point border.
pub const RADIUS_INNER: f32 = RADIUS_8 - 1.;

/// Control heights: an icon button inside a line, then the Small, Regular and Large controls.
pub const HEIGHT_INLINE: f32 = 20.;
pub const HEIGHT_SMALL: f32 = 24.;
pub const HEIGHT_REGULAR: f32 = 28.;
pub const HEIGHT_LARGE: f32 = 32.;
pub const ROW_MENU: f32 = 30.;
pub const ROW_TAB: f32 = 34.;
pub const PANEL_HEAD: f32 = 46.;
/// A menu that picks one option (an agent, a model, a release).
pub const MENU_PICKER: f32 = 240.;
/// A menu that lists named things (projects, tabs, ports, queues).
pub const MENU_LIST: f32 = 320.;
/// The quick switcher and the file list, which show long paths and notes.
pub const MENU_WIDE: f32 = 560.;

/// Icon sizes: in chips and close marks, beside text, in icon buttons, in navigation.
pub const ICON_XS: f32 = 11.;
pub const ICON_SM: f32 = 13.;
pub const ICON_MD: f32 = 15.;
pub const ICON_LG: f32 = 17.;

/// A text size and its line height, set together: one call per size, so a text never takes its
/// line height from a parent of another size. A line that needs another line height says why
/// beside its `.line_height(..)`.
pub trait Typeset: gpui::Styled + Sized {
    fn type_mark(self) -> Self {
        self.text_size(gpui::px(TEXT_MARK)).line_height(gpui::px(LINE_MARK))
    }
    fn type_xs(self) -> Self {
        self.text_size(gpui::px(TEXT_XS)).line_height(gpui::px(LINE_XS))
    }
    fn type_sm(self) -> Self {
        self.text_size(gpui::px(TEXT_SM)).line_height(gpui::px(LINE_SM))
    }
    fn type_base(self) -> Self {
        self.text_size(gpui::px(TEXT_BASE)).line_height(gpui::px(LINE_BASE))
    }
    fn type_md(self) -> Self {
        self.text_size(gpui::px(TEXT_MD)).line_height(gpui::px(LINE_MD))
    }
    fn type_lg(self) -> Self {
        self.text_size(gpui::px(TEXT_LG)).line_height(gpui::px(LINE_LG))
    }
    /// Reading text: an agent's message, a description, a task's file.
    fn type_read(self) -> Self {
        self.text_size(gpui::px(TEXT_LG)).line_height(gpui::px(LINE_READ))
    }
    fn type_xl(self) -> Self {
        self.text_size(gpui::px(TEXT_XL)).line_height(gpui::px(LINE_XL))
    }
    fn type_title(self) -> Self {
        self.text_size(gpui::px(TEXT_TITLE)).line_height(gpui::px(LINE_TITLE))
    }
    fn type_figure(self) -> Self {
        self.text_size(gpui::px(TEXT_FIGURE)).line_height(gpui::px(LINE_FIGURE))
    }
}

impl<T: gpui::Styled> Typeset for T {}

// The OpenType features the app turns on, decided here once. GPUI gives an element's set to its
// text whole: a child's set replaces its parent's and adds nothing to it, so each set is complete.
// The shipped Inter has `calt` (on unless turned off), `cv11` and `tnum`; it has no `liga`, so the
// site's `liga` does nothing here. Letter spacing: GPUI 0.3 has no tracking setting at all, so the
// brand's tighter headings come from the display cut alone.
fn features(tags: &[&str]) -> FontFeatures {
    FontFeatures(Arc::new(tags.iter().map(|t| (t.to_string(), 1)).collect()))
}

/// Interface text, set by the window: Inter's own letters and marks. Not `tnum`: in Inter that
/// feature also swaps the hyphen for a figure-wide one, so "atlas-api" read "atlas - api" in every
/// name and label while the window had it.
pub fn features_ui() -> FontFeatures {
    static F: LazyLock<FontFeatures> = LazyLock::new(|| features(&[]));
    F.clone()
}

/// Figures that keep their width, said where a number is drawn: a count, a time, a column of
/// numbers. For an element that holds figures, not a name or a sentence.
pub fn tnum() -> FontFeatures {
    static F: LazyLock<FontFeatures> = LazyLock::new(|| features(&["tnum"]));
    F.clone()
}

/// A title in DISPLAY: the single-storey a of the site's headings, and proportional figures.
pub fn features_title() -> FontFeatures {
    static F: LazyLock<FontFeatures> = LazyLock::new(|| features(&["cv11"]));
    F.clone()
}

/// The figure on a tile: a title's letters with even-width figures.
pub fn features_figure() -> FontFeatures {
    static F: LazyLock<FontFeatures> = LazyLock::new(|| features(&["cv11", "tnum"]));
    F.clone()
}

/// Reading text, an agent's message or a task's file: Inter's own letters and proportional figures.
pub fn features_read() -> FontFeatures {
    static F: LazyLock<FontFeatures> = LazyLock::new(|| features(&[]));
    F.clone()
}

/// The mark of the company behind an agent, as the co:op site draws it. An
/// agent the window cannot name has no mark.
pub fn mark(agent: &str) -> Option<&'static str> {
    match agent.to_lowercase().as_str() {
        "claude" => Some("marks/claude.svg"),
        "codex" | "openai" => Some("marks/openai.svg"),
        "grok" => Some("marks/grok.svg"),
        "antigravity" | "gemini" => Some("marks/antigravity.svg"),
        _ => None,
    }
}

pub struct Assets;

macro_rules! icon {
    ($body:expr) => {
        concat!(
            r##"<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24" fill="none" stroke="#000" stroke-width="1.75" stroke-linecap="round" stroke-linejoin="round">"##,
            $body,
            "</svg>"
        )
    };
}

/// The Lucide pictures by file name. `glyph::Glyph` says what each one means; a view names a
/// Glyph, never a file.
pub(crate) fn icon_svg(name: &str) -> Option<&'static str> {
    // Lucide (lucide.dev, ISC licence): one consistent set, drawn on a 24-unit grid.
    Some(match name {
        "overview" => icon!(
            r#"<rect width="7" height="9" x="3" y="3" rx="1"/> <rect width="7" height="5" x="14" y="3" rx="1"/> <rect width="7" height="9" x="14" y="12" rx="1"/> <rect width="7" height="5" x="3" y="16" rx="1"/>"#
        ),
        "tasks" => icon!(r#"<rect width="18" height="18" x="3" y="3" rx="2"/> <path d="M8 7v7"/> <path d="M12 7v4"/> <path d="M16 7v9"/>"#),
        // A page with a line added and a line taken away: changes to review.
        "diff" => icon!(r#"<path d="M15 2H6a2 2 0 0 0-2 2v16a2 2 0 0 0 2 2h12a2 2 0 0 0 2-2V7Z"/> <path d="M9 10h6"/> <path d="M12 7v6"/> <path d="M9 17h6"/>"#),
        "network" => icon!(
            r#"<rect x="16" y="16" width="6" height="6" rx="1"/> <rect x="2" y="16" width="6" height="6" rx="1"/> <rect x="9" y="2" width="6" height="6" rx="1"/> <path d="M5 16v-3a1 1 0 0 1 1-1h12a1 1 0 0 1 1 1v3"/> <path d="M12 12V8"/>"#
        ),
        // co:op's own drawings, on Lucide's grid: 24 units, stroke 1.75, round caps and joins.
        // One cube seen from a corner: a box.
        "box" => icon!(r#"<path d="M21 8a2 2 0 0 0-1-1.73l-7-4a2 2 0 0 0-2 0l-7 4A2 2 0 0 0 3 8v8a2 2 0 0 0 1 1.73l7 4a2 2 0 0 0 2 0l7-4A2 2 0 0 0 21 16Z"/> <path d="m3.3 7 8.7 5 8.7-5"/> <path d="M12 22V12"/>"#),
        // The box's outline with a play mark in it: a plain run in a box.
        "box-run" => icon!(r#"<path d="M21 8a2 2 0 0 0-1-1.73l-7-4a2 2 0 0 0-2 0l-7 4A2 2 0 0 0 3 8v8a2 2 0 0 0 1 1.73l7 4a2 2 0 0 0 2 0l7-4A2 2 0 0 0 21 16Z"/> <path d="M10 9v6l5-3z"/>"#),
        // The project splits in two: one side goes on as the project (a node), the other is its
        // copy in a box. Its Y shape keeps it apart from the L of a branch or a merge.
        "fork" => icon!(r#"<circle cx="12" cy="18" r="3"/> <path d="M12 15v-3"/> <path d="M18 9.5v1.5c0 .6-.4 1-1 1H7c-.6 0-1-.4-1-1V9"/> <circle cx="6" cy="6" r="3"/> <rect x="14.5" y="2.5" width="7" height="7" rx="1.5"/>"#),
        // Two steps of a pipeline and the line a job takes from one to the next.
        "pipeline" => icon!(r#"<rect x="2" y="3" width="6" height="6" rx="1.5"/> <rect x="16" y="15" width="6" height="6" rx="1.5"/> <path d="M8 6h2a2 2 0 0 1 2 2v8a2 2 0 0 0 2 2h2"/>"#),
        // A track with one arrowhead, and the one task in hand riding on it.
        "loop-track" => icon!(
            r#"<path d="M15 5h1a7 7 0 0 1 0 14H8A7 7 0 0 1 8 5h3"/> <path d="m12 2 3 3-3 3"/> <circle cx="12" cy="19" r="1.5" fill="currentColor"/>"#
        ),
        // A shield with two written lines: the network rules.
        "shield-rules" => icon!(r#"<path d="M20 13c0 5-3.5 7.5-7.66 8.95a1 1 0 0 1-.67-.01C7.5 20.5 4 18 4 13V6a1 1 0 0 1 1-1c2 0 4.5-1.2 6.24-2.72a1.17 1.17 0 0 1 1.52 0C14.51 3.81 17 5 19 5a1 1 0 0 1 1 1z"/> <path d="M9 10h6"/> <path d="M9 14h4"/>"#),
        // The same shield with a question: a rule was asked for and waits for an answer.
        "shield-asks" => icon!(r#"<path d="M20 13c0 5-3.5 7.5-7.66 8.95a1 1 0 0 1-.67-.01C7.5 20.5 4 18 4 13V6a1 1 0 0 1 1-1c2 0 4.5-1.2 6.24-2.72a1.17 1.17 0 0 1 1.52 0C14.51 3.81 17 5 19 5a1 1 0 0 1 1 1z"/> <path d="M8.8 9.2a3.3 3.3 0 0 1 6.4 1.1c0 2.2-3.2 3.2-3.2 3.2"/> <path d="M12 17h.01"/>"#),
        // An open tray with what waits above it.
        "tray" => icon!(r#"<path d="M2 11h5.5l2 3h5l2-3H22v7a2 2 0 0 1-2 2H4a2 2 0 0 1-2-2z"/> <circle cx="12" cy="5" r="1.75" fill="currentColor"/>"#),
        // The commit's line through a done task in place of its node.
        "task-closed" => icon!(r#"<rect x="5" y="5" width="14" height="14" rx="2"/> <path d="m8.5 12 2.5 2.5 4.5-5"/> <path d="M2 12h3"/> <path d="M19 12h3"/>"#),
        // The agent's head with a four-point star for an antenna.
        "super-agent" => icon!(
            r#"<rect width="16" height="11" x="4" y="9" rx="2"/> <path d="M9 13.5v2"/> <path d="M15 13.5v2"/> <path d="M2 14.5h2"/> <path d="M20 14.5h2"/> <path d="M12 1 13 3.5 15.5 4.5 13 5.5 12 8 11 5.5 8.5 4.5 11 3.5Z"/>"#
        ),
        "accounts" => icon!(r#"<path d="M18 20a6 6 0 0 0-12 0"/> <circle cx="12" cy="10" r="4"/> <circle cx="12" cy="12" r="10"/>"#),
        "check" => icon!(r#"<path d="M20 6 9 17l-5-5"/>"#),
        "alert" => icon!(
            r#"<path d="m21.73 18-8-14a2 2 0 0 0-3.48 0l-8 14A2 2 0 0 0 4 21h16a2 2 0 0 0 1.73-3"/> <path d="M12 9v4"/> <path d="M12 17h.01"/>"#
        ),
        "pull-request" => icon!(
            r#"<circle cx="6" cy="6" r="3"/> <circle cx="6" cy="18" r="3"/> <circle cx="18" cy="18" r="3"/> <path d="M6 9v6m12 0V8a2 2 0 0 0-2-2h-4m3-3-3 3 3 3"/>"#
        ),
        "pull-request-closed" => icon!(
            r#"<circle cx="6" cy="6" r="3"/> <circle cx="6" cy="18" r="3"/> <circle cx="18" cy="18" r="3"/> <path d="M6 9v6m12 0v-3m-3-9 6 6m0-6-6 6"/>"#
        ),
        "branch" => icon!(
            r#"<line x1="6" x2="6" y1="3" y2="15"/> <circle cx="18" cy="6" r="3"/> <circle cx="6" cy="18" r="3"/> <path d="M18 9a9 9 0 0 1-9 9"/>"#
        ),
        "backpack" => icon!(r#"<path d="M4 10a4 4 0 0 1 4-4h8a4 4 0 0 1 4 4v10a2 2 0 0 1-2 2H6a2 2 0 0 1-2-2z"/> <path d="M8 22v-6a2 2 0 0 1 2-2h4a2 2 0 0 1 2 2v6"/> <path d="M8 10h8"/> <path d="M9 6V4a2 2 0 0 1 2-2h2a2 2 0 0 1 2 2v2"/>"#),
        "settings" => icon!(r#"<path d="M14 17H5"/> <path d="M19 7h-9"/> <circle cx="17" cy="17" r="3"/> <circle cx="7" cy="7" r="3"/>"#),
        "keyboard" => icon!(
            r#"<path d="M10 8h.01"/> <path d="M12 12h.01"/> <path d="M14 8h.01"/> <path d="M16 12h.01"/> <path d="M18 8h.01"/> <path d="M6 8h.01"/> <path d="M7 16h10"/> <path d="M8 12h.01"/> <rect width="20" height="16" x="2" y="4" rx="2"/>"#
        ),
        "plug" => icon!(r#"<path d="M12 22v-5"/> <path d="M9 8V2"/> <path d="M15 8V2"/> <path d="M18 8v5a4 4 0 0 1-4 4h-4a4 4 0 0 1-4-4V8Z"/>"#),
        "book-open" => icon!(
            r#"<path d="M12 7v14"/> <path d="M3 18a1 1 0 0 1-1-1V4a1 1 0 0 1 1-1h5a4 4 0 0 1 4 4 4 4 0 0 1 4-4h5a1 1 0 0 1 1 1v13a1 1 0 0 1-1 1h-6a3 3 0 0 0-3 3 3 3 0 0 0-3-3z"/>"#
        ),
        "server" => icon!(r#"<rect width="20" height="8" x="2" y="2" rx="2" ry="2"/> <rect width="20" height="8" x="2" y="14" rx="2" ry="2"/> <path d="M6 6h.01"/> <path d="M6 18h.01"/>"#),
        "key" => icon!(
            r#"<path d="M2.586 17.414A2 2 0 0 0 2 18.828V21a1 1 0 0 0 1 1h3a1 1 0 0 0 1-1v-1a1 1 0 0 1 1-1h1a1 1 0 0 0 1-1v-1a1 1 0 0 1 1-1h.172a2 2 0 0 0 1.414-.586l.814-.814a6.5 6.5 0 1 0-4-4z"/> <circle cx="16.5" cy="7.5" r=".5" fill="currentColor"/>"#
        ),
        "ban" => icon!(r#"<circle cx="12" cy="12" r="10"/> <path d="m4.9 4.9 14.2 14.2"/>"#),
        "commit" => {
            icon!(r#"<circle cx="12" cy="12" r="3"/> <line x1="3" x2="9" y1="12" y2="12"/> <line x1="15" x2="21" y1="12" y2="12"/>"#)
        }
        // Its arc spans y 2 to 19: moved down 1.5 to sit centered in the box.
        "gauge" => icon!(r#"<g transform="translate(0 1.5)"><path d="m12 14 4-4"/> <path d="M3.34 19a10 10 0 1 1 17.32 0"/></g>"#),
        "question" => icon!(r#"<circle cx="12" cy="12" r="10"/> <path d="M9.09 9a3 3 0 0 1 5.83 1c0 2-3 3-3 3"/> <path d="M12 17h.01"/>"#),
        "arrow" => icon!(r#"<path d="M5 12h14"/> <path d="m12 5 7 7-7 7"/>"#),
        "flame" => icon!(
            r#"<path d="M8.5 14.5A2.5 2.5 0 0 0 11 12c0-1.38-.5-2-1-3-1.072-2.143-.224-4.054 2-6 .5 2.5 2 4.9 4 6.5 2 1.6 3 3.5 3 5.5a7 7 0 1 1-14 0c0-1.153.433-2.294 1-3a2.5 2.5 0 0 0 2.5 2.5z"/>"#
        ),
        "arrow-left" => icon!(r#"<path d="M19 12H5"/> <path d="m12 19-7-7 7-7"/>"#),
        "undo" => icon!(r#"<path d="m9 4-6 6 6 6M3 10h12a5 5 0 0 1 0 10h-3"/>"#),
        "reply" => icon!(r#"<path d="M20 18v-2a4 4 0 0 0-4-4H4"/> <path d="m9 17-5-5 5-5"/>"#),
        "retry" => icon!(r#"<path d="M21 12a9 9 0 1 1-9-9c2.52 0 4.93 1 6.74 2.74L21 8"/> <path d="M21 3v5h-5"/>"#),
        "plus" => icon!(r#"<path d="M5 12h14"/> <path d="M12 5v14"/>"#),
        "comment" => icon!(r#"<path d="M21 15a2 2 0 0 1-2 2H7l-4 4V5a2 2 0 0 1 2-2h14a2 2 0 0 1 2 2z"/>"#),
        "minus" => icon!(r#"<path d="M5 12h14"/>"#),
        "wrap" => icon!(r#"<path d="M3 6h18"/> <path d="M3 12h15a3 3 0 1 1 0 6h-4"/> <path d="m16 16-2 2 2 2"/> <path d="M3 18h7"/>"#),
        // The side list shown: its chevron points the way it hides.
        "sidebar" => icon!(r#"<rect width="18" height="18" x="3" y="3" rx="2"/> <path d="M9 3v18"/> <path d="m16 15-3-3 3-3"/>"#),
        "x" => icon!(r#"<path d="M18 6 6 18"/> <path d="m6 6 12 12"/>"#),
        "trash" => icon!(
            r#"<path d="M10 11v6"/> <path d="M14 11v6"/> <path d="M19 6v14a2 2 0 0 1-2 2H7a2 2 0 0 1-2-2V6"/> <path d="M3 6h18"/> <path d="M8 6V4a2 2 0 0 1 2-2h4a2 2 0 0 1 2 2v2"/>"#
        ),
        "maximize" => icon!(r#"<path d="M15 3h6v6"/> <path d="m21 3-7 7"/> <path d="m3 21 7-7"/> <path d="M9 21H3v-6"/>"#),
        "minimize" => icon!(r#"<path d="m14 10 7-7"/> <path d="M20 10h-6V4"/> <path d="m3 21 7-7"/> <path d="M4 14h6v6"/>"#),
        "power" => icon!(r#"<path d="M12 2v10"/> <path d="M18.4 6.6a9 9 0 1 1-12.77.04"/>"#),
        "copy" => icon!(
            r#"<rect width="14" height="14" x="8" y="8" rx="2" ry="2"/> <path d="M4 16c-1.1 0-2-.9-2-2V4c0-1.1.9-2 2-2h10c1.1 0 2 .9 2 2"/>"#
        ),
        // A prompt large enough to read at 13 points.
        "terminal" => icon!(r#"<rect width="18" height="18" x="3" y="3" rx="2"/> <path d="m7 9 3 3-3 3"/> <path d="M13 15h4"/>"#),
        "activity" => icon!(
            r#"<path d="M22 12h-2.48a2 2 0 0 0-1.93 1.46l-2.35 8.36a.25.25 0 0 1-.48 0L9.24 2.18a.25.25 0 0 0-.48 0l-2.35 8.36A2 2 0 0 1 4.49 12H2"/>"#
        ),
        "clock" => icon!(r#"<circle cx="12" cy="12" r="10"/> <polyline points="12 6 12 12 16 14"/>"#),
        "editor" => icon!(r#"<polyline points="16 18 22 12 16 6"/> <polyline points="8 6 2 12 8 18"/>"#),
        "down" => icon!(r#"<path d="M12 5v14"/> <path d="m19 12-7 7-7-7"/>"#),
        "up" => icon!(r#"<path d="m5 12 7-7 7 7"/> <path d="M12 19V5"/>"#),
        "arrow-up-from-line" => icon!(r#"<path d="m18 9-6-6-6 6"/> <path d="M12 3v14"/> <path d="M5 21h14"/>"#),
        "arrow-down-to-line" => icon!(r#"<path d="M12 17V3"/> <path d="m6 11 6 6 6-6"/> <path d="M19 21H5"/>"#),
        "search" => icon!(r#"<circle cx="11" cy="11" r="8"/> <path d="m21 21-4.3-4.3"/>"#),
        "left" => icon!(r#"<path d="m15 18-6-6 6-6"/>"#),
        "chevron-down" => icon!(r#"<path d="m6 9 6 6 6-6"/>"#),
        "chevrons-up" => icon!(r#"<path d="m17 11-5-5-5 5"/> <path d="m17 18-5-5-5 5"/>"#),
        "chevrons-down" => icon!(r#"<path d="m7 6 5 5 5-5"/> <path d="m7 13 5 5 5-5"/>"#),
        "sliders" => icon!(
            r#"<path d="M21 4h-7"/> <path d="M10 4H3"/> <path d="M21 12h-9"/> <path d="M8 12H3"/> <path d="M21 20h-5"/> <path d="M12 20H3"/> <path d="M14 2v4"/> <path d="M8 10v4"/> <path d="M16 18v4"/>"#
        ),
        "right" => icon!(r#"<path d="m9 18 6-6-6-6"/>"#),
        "paperclip" => icon!(
            r#"<path d="M13.234 20.252 21 12.3"/> <path d="m16 6-8.414 8.586a2 2 0 0 0 0 2.828 2 2 0 0 0 2.828 0l8.414-8.586a4 4 0 0 0 0-5.656 4 4 0 0 0-5.656 0l-8.415 8.585a6 6 0 1 0 8.486 8.486"/>"#
        ),
        "image" => icon!(
            r#"<rect width="18" height="18" x="3" y="3" rx="2" ry="2"/> <circle cx="9" cy="9" r="2"/> <path d="m21 15-3.086-3.086a2 2 0 0 0-2.828 0L6 21"/>"#
        ),
        "file" => icon!(r#"<path d="M15 2H6a2 2 0 0 0-2 2v16a2 2 0 0 0 2 2h12a2 2 0 0 0 2-2V7Z"/> <path d="M14 2v4a2 2 0 0 0 2 2h4"/>"#),
        "eye" => icon!(
            r#"<path d="M2.062 12.348a1 1 0 0 1 0-.696 10.75 10.75 0 0 1 19.876 0 1 1 0 0 1 0 .696 10.75 10.75 0 0 1-19.876 0"/> <circle cx="12" cy="12" r="3"/>"#
        ),
        "bolt" => icon!(
            r#"<path d="M4 14a1 1 0 0 1-.78-1.63l9.9-10.2a.5.5 0 0 1 .86.46l-1.92 6.02A1 1 0 0 0 13 10h7a1 1 0 0 1 .78 1.63l-9.9 10.2a.5.5 0 0 1-.86-.46l1.92-6.02A1 1 0 0 0 11 14z"/>"#
        ),
        "layers" => icon!(
            r#"<path d="M12.83 2.18a2 2 0 0 0-1.66 0L2.6 6.08a1 1 0 0 0 0 1.83l8.58 3.91a2 2 0 0 0 1.66 0l8.58-3.9a1 1 0 0 0 0-1.83z"/> <path d="M2 12a1 1 0 0 0 .58.91l8.6 3.91a2 2 0 0 0 1.65 0l8.58-3.9A1 1 0 0 0 22 12"/> <path d="M2 17a1 1 0 0 0 .58.91l8.6 3.91a2 2 0 0 0 1.65 0l8.58-3.9A1 1 0 0 0 22 17"/>"#
        ),
        "chip" => icon!(
            r#"<rect width="16" height="16" x="4" y="4" rx="2"/> <rect width="6" height="6" x="9" y="9" rx="1"/> <path d="M15 2v2"/> <path d="M15 20v2"/> <path d="M2 15h2"/> <path d="M2 9h2"/> <path d="M20 15h2"/> <path d="M20 9h2"/> <path d="M9 2v2"/> <path d="M9 20v2"/>"#
        ),
        "folder" => icon!(
            r#"<path d="M20 20a2 2 0 0 0 2-2V8a2 2 0 0 0-2-2h-7.9a2 2 0 0 1-1.69-.9L9.6 3.9A2 2 0 0 0 7.93 3H4a2 2 0 0 0-2 2v13a2 2 0 0 0 2 2Z"/>"#
        ),
        "pencil" => icon!(
            r#"<path d="M12 20h9"/> <path d="M16.376 3.622a1 1 0 0 1 3.002 3.002L7.368 18.635a2 2 0 0 1-.855.506l-2.872.838a.5.5 0 0 1-.62-.62l.838-2.872a2 2 0 0 1 .506-.854z"/> <path d="m15 5 3 3"/>"#
        ),
        "external" => {
            icon!(r#"<path d="M15 3h6v6"/> <path d="M10 14 21 3"/> <path d="M18 13v6a2 2 0 0 1-2 2H5a2 2 0 0 1-2-2V8a2 2 0 0 1 2-2h6"/>"#)
        }
        "ring" => icon!(r#"<circle cx="12" cy="12" r="10"/>"#),
        "spinner" => icon!(
            r#"<defs><linearGradient id="sweep"><stop stop-opacity="0"/><stop offset="1"/></linearGradient></defs>
               <circle cx="12" cy="12" r="10" stroke-opacity=".16"/>
               <path d="M2 12a10 10 0 0 1 20 0" stroke="url(#sweep)"/>"#
        ),
        "circle-check-big" => icon!(r#"<path d="M21.801 10A10 10 0 1 1 17 3.335"/> <path d="m9 11 3 3L22 4"/>"#),
        "info" => icon!(r#"<circle cx="12" cy="12" r="10"/> <path d="M12 16v-4"/> <path d="M12 8h.01"/>"#),
        "lightbulb" => icon!(
            r#"<path d="M15 14c.2-1 .7-1.7 1.5-2.5 1-.9 1.5-2.2 1.5-3.5A6 6 0 0 0 6 8c0 1 .2 2.2 1.5 3.5.7.7 1.3 1.5 1.5 2.5"/> <path d="M9 18h6"/> <path d="M10 22h4"/>"#
        ),
        "x-circle" => icon!(r#"<circle cx="12" cy="12" r="10"/> <path d="m15 9-6 6"/> <path d="m9 9 6 6"/>"#),
        "box-check" => icon!(r#"<rect width="18" height="18" x="3" y="3" rx="2"/> <path d="m9 12 2 2 4-4"/>"#),
        "bot" => icon!(
            r#"<path d="M12 8V4H8"/> <rect width="16" height="12" x="4" y="8" rx="2"/> <path d="M2 14h2"/> <path d="M20 14h2"/> <path d="M15 13v2"/> <path d="M9 13v2"/>"#
        ),
        "merge" => icon!(r#"<circle cx="18" cy="18" r="3"/> <circle cx="6" cy="6" r="3"/> <path d="M6 21V9a9 9 0 0 0 9 9"/>"#),
        "sparkles" => icon!(
            r#"<path d="M9.937 15.5A2 2 0 0 0 8.5 14.063l-6.135-1.582a.5.5 0 0 1 0-.962L8.5 9.936A2 2 0 0 0 9.937 8.5l1.582-6.135a.5.5 0 0 1 .963 0L14.063 8.5A2 2 0 0 0 15.5 9.937l6.135 1.581a.5.5 0 0 1 0 .964L15.5 14.063a2 2 0 0 0-1.437 1.437l-1.582 6.135a.5.5 0 0 1-.963 0z"/> <path d="M20 3v4"/> <path d="M22 5h-4"/> <path d="M4 17v2"/> <path d="M5 18H3"/>"#
        ),
        "play" => icon!(r#"<path d="M7 4.5v15l12-7.5z"/>"#),
        "pause" => icon!(r#"<path d="M8 5v14M16 5v14"/>"#),
        "dot" => icon!(r#"<circle cx="12" cy="12" r="2.4"/>"#),
        "more" => icon!(r#"<circle cx="5" cy="12" r="1"/> <circle cx="12" cy="12" r="1"/> <circle cx="19" cy="12" r="1"/>"#),
        "banknote" => icon!(r#"<rect width="20" height="12" x="2" y="6" rx="2"/> <circle cx="12" cy="12" r="2"/> <path d="M6 12h.01M18 12h.01"/>"#),
        "snowflake" => icon!(
            r#"<line x1="2" x2="22" y1="12" y2="12"/> <line x1="12" x2="12" y1="2" y2="22"/> <path d="m20 16-4-4 4-4"/> <path d="m4 8 4 4-4 4"/> <path d="m16 4-4 4-4-4"/> <path d="m8 20 4-4 4 4"/>"#
        ),
        "mic" => icon!(r#"<path d="M12 19v3"/> <path d="M19 10v2a7 7 0 0 1-14 0v-2"/> <rect x="9" y="2" width="6" height="13" rx="3"/>"#),
        // A paper plane with two lines behind it: several messages leave as one.
        "send-all" => icon!(
            r#"<path d="M9.6 4.6a.45.45 0 0 0-.62.57l2.35 6.2a1.8 1.8 0 0 1 0 1.26l-2.35 6.2a.45.45 0 0 0 .62.57l12.1-6.99a.47.47 0 0 0 0-.82z"/> <path d="M2 9h3.5"/> <path d="M2 15h3.5"/>"#
        ),
        // A paper plane inside a turning arrow: the queue starts sending again.
        "send-again" => icon!(
            r#"<path d="M21 12a9 9 0 1 1-2.64-6.36L21 8"/> <path d="M21 3v5h-5"/> <path d="M9.3 8.6a.3.3 0 0 0-.42.38l1.1 2.6a1.1 1.1 0 0 1 0 .84l-1.1 2.6a.3.3 0 0 0 .42.38l6.3-3.13a.3.3 0 0 0 0-.54z"/>"#
        ),
        "send-horizontal" => icon!(
            r#"<path d="M3.714 3.048a.498.498 0 0 0-.683.627l2.843 7.627a2 2 0 0 1 0 1.396l-2.842 7.627a.498.498 0 0 0 .682.627l18-8.5a.5.5 0 0 0 0-.904z"/> <path d="M6 12h16"/>"#
        ),
        "arrow-up-narrow-wide" => icon!(r#"<path d="m3 8 4-4 4 4"/> <path d="M7 4v16"/> <path d="M11 12h4"/> <path d="M11 16h7"/> <path d="M11 20h10"/>"#),
        "arrow-down-wide-narrow" => icon!(r#"<path d="m3 16 4 4 4-4"/> <path d="M7 20V4"/> <path d="M11 4h10"/> <path d="M11 8h7"/> <path d="M11 12h4"/>"#),
        "stamp" => icon!(
            r#"<path d="M14 13V8.5C14 7 15 7 15 5a3 3 0 0 0-6 0c0 2 1 2 1 3.5V13"/> <path d="M20 15.5a2.5 2.5 0 0 0-2.5-2.5h-11A2.5 2.5 0 0 0 4 15.5V17a1 1 0 0 0 1 1h14a1 1 0 0 0 1-1z"/> <path d="M5 22h14"/>"#
        ),
        "files" => icon!(
            r#"<path d="M15 2h-4a2 2 0 0 0-2 2v11a2 2 0 0 0 2 2h8a2 2 0 0 0 2-2V8"/> <path d="M16.706 2.706A2.4 2.4 0 0 0 15 2v5a1 1 0 0 0 1 1h5a2.4 2.4 0 0 0-.706-1.706z"/> <path d="M5 7a2 2 0 0 0-2 2v11a2 2 0 0 0 2 2h8a2 2 0 0 0 1.732-1"/>"#
        ),
        "blocks" => icon!(
            r#"<path d="M10 22V7a1 1 0 0 0-1-1H4a2 2 0 0 0-2 2v12a2 2 0 0 0 2 2h12a2 2 0 0 0 2-2v-5a1 1 0 0 0-1-1H2"/> <rect x="14" y="2" width="8" height="8" rx="1"/>"#
        ),
        "corner-down-right" => icon!(r#"<path d="m15 10 5 5-5 5"/> <path d="M4 4v7a4 4 0 0 0 4 4h12"/>"#),
        "panel-bottom-close" => icon!(r#"<rect width="18" height="18" x="3" y="3" rx="2"/> <path d="M3 15h18"/> <path d="m15 8-3 3-3-3"/>"#),
        "circle-dashed" => icon!(
            r#"<path d="M10.1 2.182a10 10 0 0 1 3.8 0"/> <path d="M13.9 21.818a10 10 0 0 1-3.8 0"/> <path d="M17.609 3.721a10 10 0 0 1 2.69 2.7"/> <path d="M2.182 13.9a10 10 0 0 1 0-3.8"/> <path d="M20.279 17.609a10 10 0 0 1-2.7 2.69"/> <path d="M21.818 10.1a10 10 0 0 1 0 3.8"/> <path d="M3.721 6.391a10 10 0 0 1 2.7-2.69"/> <path d="M6.391 20.279a10 10 0 0 1-2.69-2.7"/>"#
        ),
        // States: each a drawing of its own (`glyph::State`), never only a color.
        "sidebar@off" => icon!(r#"<rect width="18" height="18" x="3" y="3" rx="2"/> <path d="M9 3v18"/> <path d="m14 9 3 3-3 3"/>"#),
        // Wrap off: the second line runs on past the right edge.
        "wrap@off" => icon!(r#"<path d="M3 6h18"/> <path d="M3 12h15"/> <path d="m15 9 3 3-3 3"/> <path d="M3 18h7"/>"#),
        "fold-all" => icon!(r#"<path d="m7 20 5-5 5 5"/> <path d="m7 4 5 5 5-5"/>"#),
        "fold-all@off" => icon!(r#"<path d="m7 15 5 5 5-5"/> <path d="m7 9 5-5 5 5"/>"#),
        // Not looked at yet: the pupil filled. Looked at: a check for a pupil.
        "eye@unseen" => icon!(r#"<path d="M2.062 12.348a1 1 0 0 1 0-.696 10.75 10.75 0 0 1 19.876 0 1 1 0 0 1 0 .696 10.75 10.75 0 0 1-19.876 0"/> <circle cx="12" cy="12" r="3" fill="currentColor"/>"#),
        "eye@done" => icon!(r#"<path d="M2.062 12.348a1 1 0 0 1 0-.696 10.75 10.75 0 0 1 19.876 0 1 1 0 0 1 0 .696 10.75 10.75 0 0 1-19.876 0"/> <path d="m9.5 12 1.75 1.75 3.25-3.5"/>"#),
        "copy@done" => icon!(
            r#"<path d="m12 15 2 2 4-4"/> <rect width="14" height="14" x="8" y="8" rx="2" ry="2"/> <path d="M4 16c-1.1 0-2-.9-2-2V4c0-1.1.9-2 2-2h10c1.1 0 2 .9 2 2"/>"#
        ),
        // The log open: a filled bar along the top, the prompt lower under it.
        "terminal@open" => icon!(r#"<rect width="18" height="18" x="3" y="3" rx="2"/> <path d="M3 9V5a2 2 0 0 1 2-2h14a2 2 0 0 1 2 2v4z" fill="currentColor"/> <path d="m7 12 3 3-3 3"/> <path d="M13 18h4"/>"#),
        // Show fewer: the fold's chevron turned up.
        "chevron-down@open" => icon!(r#"<path d="m18 15-6-6-6 6"/>"#),
        // Changed from the defaults: a filled dot takes the top line's right end.
        "sliders@changed" => icon!(
            r#"<circle cx="19" cy="4" r="3" fill="currentColor" stroke="none"/> <path d="M10 4H3"/> <path d="M21 12h-9"/> <path d="M8 12H3"/> <path d="M21 20h-5"/> <path d="M12 20H3"/> <path d="M14 2v4"/> <path d="M8 10v4"/> <path d="M16 18v4"/>"#
        ),
        // Press again to stop: the stop square, unlike Failed's crossed circle.
        "power@armed" => icon!(r#"<rect width="18" height="18" x="3" y="3" rx="2"/> <rect width="8" height="8" x="8" y="8" rx="1" fill="currentColor"/>"#),
        // An agent at work: three eyes, which light in turn while it works.
        "bot@working" => icon!(
            r#"<path d="M12 8V4H8"/> <rect width="16" height="12" x="4" y="8" rx="2"/> <path d="M2 14h2"/> <path d="M20 14h2"/> <path d="M8 13v2"/> <path d="M12 13v2"/> <path d="M16 13v2"/>"#
        ),
        "tray@empty" => icon!(r#"<path d="M2 11h5.5l2 3h5l2-3H22v7a2 2 0 0 1-2 2H4a2 2 0 0 1-2-2z"/>"#),
        // The page shown now, in the rail: the same outline with its closed parts filled.
        "backpack@chosen" => icon!(r#"<path d="M4 10a4 4 0 0 1 4-4h8a4 4 0 0 1 4 4v10a2 2 0 0 1-2 2H6a2 2 0 0 1-2-2z"/> <path d="M8 22v-6a2 2 0 0 1 2-2h4a2 2 0 0 1 2 2v6z" fill="currentColor"/> <path d="M8 10h8"/> <path d="M9 6V4a2 2 0 0 1 2-2h2a2 2 0 0 1 2 2v2"/>"#),
        "tray@chosen" => icon!(r#"<path d="M2 11h5.5l2 3h5l2-3H22v7a2 2 0 0 1-2 2H4a2 2 0 0 1-2-2z" fill="currentColor"/> <circle cx="12" cy="5" r="1.75" fill="currentColor"/>"#),
        "tray@chosen-empty" => icon!(r#"<path d="M2 11h5.5l2 3h5l2-3H22v7a2 2 0 0 1-2 2H4a2 2 0 0 1-2-2z" fill="currentColor"/>"#),
        "overview@chosen" => icon!(
            r#"<g fill="currentColor"><rect width="7" height="9" x="3" y="3" rx="1"/> <rect width="7" height="5" x="14" y="3" rx="1"/> <rect width="7" height="9" x="14" y="12" rx="1"/> <rect width="7" height="5" x="3" y="16" rx="1"/></g>"#
        ),
        "tasks@chosen" => icon!(
            r#"<rect width="18" height="18" x="3" y="3" rx="2"/> <path fill="currentColor" stroke="none" fill-rule="evenodd" d="M5 3h14a2 2 0 0 1 2 2v14a2 2 0 0 1-2 2H5a2 2 0 0 1-2-2V5a2 2 0 0 1 2-2ZM7 6v9h2V6ZM11 6v6h2V6ZM15 6v11h2V6Z"/>"#
        ),
        "diff@chosen" => icon!(
            r#"<path d="M15 2H6a2 2 0 0 0-2 2v16a2 2 0 0 0 2 2h12a2 2 0 0 0 2-2V7Z"/> <path fill="currentColor" stroke="none" fill-rule="evenodd" d="M15 2H6a2 2 0 0 0-2 2v16a2 2 0 0 0 2 2h12a2 2 0 0 0 2-2V7ZM11 6v3H8v2h3v3h2v-3h3V9h-3V6ZM8 16v2h8v-2Z"/>"#
        ),
        "network@chosen" => icon!(
            r#"<g fill="currentColor"><rect x="16" y="16" width="6" height="6" rx="1"/> <rect x="2" y="16" width="6" height="6" rx="1"/> <rect x="9" y="2" width="6" height="6" rx="1"/></g> <path d="M5 16v-3a1 1 0 0 1 1-1h12a1 1 0 0 1 1 1v3"/> <path d="M12 12V8"/>"#
        ),
        "box@chosen" => icon!(r#"<path d="M21 8a2 2 0 0 0-1-1.73l-7-4a2 2 0 0 0-2 0l-7 4A2 2 0 0 0 3 8v8a2 2 0 0 0 1 1.73l7 4a2 2 0 0 0 2 0l7-4A2 2 0 0 0 21 16Z"/> <path d="M12 2.3 20.7 7 12 12 3.3 7Z" fill="currentColor"/> <path d="M12 22V12"/>"#),
        "accounts@chosen" => icon!(
            r#"<path d="M18 20a6 6 0 0 0-12 0" fill="currentColor"/> <circle cx="12" cy="10" r="4" fill="currentColor"/> <circle cx="12" cy="12" r="10"/>"#
        ),
        "layers@chosen" => icon!(
            r#"<path d="M12.83 2.18a2 2 0 0 0-1.66 0L2.6 6.08a1 1 0 0 0 0 1.83l8.58 3.91a2 2 0 0 0 1.66 0l8.58-3.9a1 1 0 0 0 0-1.83z" fill="currentColor"/> <path d="M2 12a1 1 0 0 0 .58.91l8.6 3.91a2 2 0 0 0 1.65 0l8.58-3.9A1 1 0 0 0 22 12"/> <path d="M2 17a1 1 0 0 0 .58.91l8.6 3.91a2 2 0 0 0 1.65 0l8.58-3.9A1 1 0 0 0 22 17"/>"#
        ),
        _ => return None,
    })
}

impl AssetSource for Assets {
    fn load(&self, path: &str) -> anyhow::Result<Option<Cow<'static, [u8]>>> {
        if let Some(name) = path.strip_prefix("icons/").and_then(|p| p.strip_suffix(".svg")) {
            return Ok(icon_svg(name).map(|s| Cow::Borrowed(s.as_bytes())));
        }
        Ok(match path {
            "marks/claude.svg" => Some(Cow::Borrowed(include_bytes!("../assets/marks/claude.svg").as_slice())),
            "marks/openai.svg" => Some(Cow::Borrowed(include_bytes!("../assets/marks/openai.svg").as_slice())),
            "marks/grok.svg" => Some(Cow::Borrowed(include_bytes!("../assets/marks/grok.svg").as_slice())),
            "marks/antigravity.svg" => Some(Cow::Borrowed(include_bytes!("../assets/marks/antigravity.svg").as_slice())),
            "coop-lockup.svg" => Some(Cow::Borrowed(include_bytes!("../assets/coop-lockup.svg").as_slice())),
            _ => None,
        })
    }

    fn list(&self, _path: &str) -> anyhow::Result<Vec<SharedString>> {
        Ok(Vec::new())
    }
}

/// The weights the styles ask for, and no other: NORMAL, MEDIUM and SEMIBOLD of Inter, SEMIBOLD of
/// Inter Display. GPUI picks the nearest file and never makes a bold of its own, so a weight with no
/// file here would silently draw another.
pub fn fonts() -> Vec<Cow<'static, [u8]>> {
    vec![
        Cow::Borrowed(include_bytes!("../assets/fonts/Inter-Regular.ttf").as_slice()),
        Cow::Borrowed(include_bytes!("../assets/fonts/Inter-Medium.ttf").as_slice()),
        Cow::Borrowed(include_bytes!("../assets/fonts/Inter-SemiBold.ttf").as_slice()),
        Cow::Borrowed(include_bytes!("../assets/fonts/InterDisplay-SemiBold.ttf").as_slice()),
    ]
}

#[cfg(test)]
pub(crate) mod tests {
    use super::*;

    const TEXT: &[f32] = &[TEXT_XS, TEXT_SM, TEXT_BASE, TEXT_MD, TEXT_LG, TEXT_XL, TEXT_TITLE, TEXT_FIGURE];
    // Past 32 a page's layout takes over: steps of 8 to 64, then anything.
    const SPACE: &[f32] =
        &[0., SPACE_1, SPACE_2, SPACE_4, SPACE_6, SPACE_8, SPACE_12, SPACE_16, SPACE_20, SPACE_24, SPACE_28, SPACE_32, 40., 48., 56., 60., 64.];
    const RADIUS: &[f32] = &[0., RADIUS_2, RADIUS_4, RADIUS_6, RADIUS_8, RADIUS_10, RADIUS_12];
    const ICON: &[f32] = &[ICON_XS, ICON_SM, ICON_MD, ICON_LG];
    const SPACE_CALLS: &[&str] = &["gap", "gap_x", "gap_y", "p", "px", "py", "pt", "pb", "pl", "pr", "m", "mx", "my", "mt", "mb", "ml", "mr"];

    /// Files still drawn with sizes off the scales. Each leaves this list in its own task; every
    /// other file under src/ is checked, new ones included.
    const NOT_YET: &[&str] = &[
    ];

    /// The shared drawing functions of pieces.rs and controls.rs, checked one by one while the rest of it waits.
    const SHARED: &[&str] = &[
        "icon", "agent_icon", "notice", "tip_frame", "pointer_gap", "joined", "section", "panel", "page_link", "panel_head", "chip", "tag",
        "status", "meter", "mono", "keycap", "dot_sep", "figure", "more_mark", "stat_tile", "scramble", "loading_state", "page_state",
        "empty", "empty_state", "diff_squares",
    ];

    /// The number a literal starts with, as in `12.` or `11.5`; None for a name or an expression.
    fn literal(rest: &str) -> Option<f32> {
        let end = rest.find(|c: char| !(c.is_ascii_digit() || c == '.')).unwrap_or(rest.len());
        rest[..end].parse().ok().filter(|_| rest[end..].starts_with(')') || rest[end..].starts_with(','))
    }

    /// Each literal text size, gap, padding, margin, radius or icon size off its scale, and each
    /// literal line height, as "line: kind value". A line that says `// scale:` and why is left alone.
    fn off_scale(source: &str, first_line: usize) -> Vec<String> {
        let mut found = Vec::new();
        for (n, line) in source.lines().enumerate() {
            if line.contains("// scale:") {
                continue;
            }
            let mut check = |kind: &str, scale: &[f32], value: Option<f32>| {
                if let Some(v) = value
                    && !scale.contains(&v)
                    && !(kind == "space" && v > 64.)
                {
                    found.push(format!("{}: {kind} {v}", first_line + n));
                }
            };
            for (at, _) in line.match_indices(".text_size(px(") {
                check("text", TEXT, literal(&line[at + 14..]));
            }
            // A line height takes a name every time; a number stays only with a `// scale:` reason.
            for (at, _) in line.match_indices(".line_height(px(") {
                check("line", &[], literal(&line[at + 16..]));
            }
            for (at, _) in line.match_indices(".rounded") {
                let rest = &line[at + 8..];
                if let Some(open) = rest.find("(px(").filter(|&o| rest[..o].chars().all(|c| c == '_' || c.is_ascii_lowercase())) {
                    check("radius", RADIUS, literal(&rest[open + 4..]));
                }
            }
            for call in SPACE_CALLS {
                for (at, _) in line.match_indices(&format!(".{call}(px(")) {
                    check("space", SPACE, literal(&line[at + call.len() + 5..]));
                }
            }
            for (at, _) in line.match_indices("icon(") {
                if line[..at].ends_with(|c: char| c.is_ascii_alphanumeric() || c == '_') {
                    continue;
                }
                let args = &line[at + 5..];
                if let Some(comma) = args.find(", ") {
                    check("icon", ICON, literal(&args[comma + 2..]));
                }
            }
        }
        found
    }

    /// The lines of `fn name(` in `source`, through the brace that closes it, and where they start.
    /// A public one comes first: a private method may share the name.
    fn function<'a>(source: &'a str, name: &str) -> Option<(&'a str, usize)> {
        let lines: Vec<&str> = source.lines().collect();
        // A generic function's name is followed by its parameters' `<`.
        let at = |head: String| lines.iter().position(|l| [head.clone(), format!("{}<", &head[..head.len() - 1])].iter().any(|h| l.trim_start().starts_with(h.as_str())));
        let start = at(format!("pub fn {name}(")).or_else(|| at(format!("pub(crate) fn {name}("))).or_else(|| at(format!("fn {name}(")))?;
        let indent = lines[start].len() - lines[start].trim_start().len();
        let end = (start..lines.len()).find(|&i| lines[i] == format!("{}}}", " ".repeat(indent)))?;
        let from = lines[..start].iter().map(|l| l.len() + 1).sum::<usize>();
        let to = lines[..=end].iter().map(|l| l.len() + 1).sum::<usize>();
        Some((&source[from..to.min(source.len())], start + 1))
    }

    pub(crate) fn sources(dir: &std::path::Path, root: &std::path::Path, out: &mut Vec<(String, String)>) {
        for entry in std::fs::read_dir(dir).unwrap().flatten() {
            let path = entry.path();
            if path.is_dir() {
                sources(&path, root, out);
            } else if path.extension().is_some_and(|e| e == "rs") {
                let name = path.strip_prefix(root).unwrap().to_string_lossy().into_owned();
                out.push((name, std::fs::read_to_string(&path).unwrap()));
            }
        }
    }

    #[test]
    fn sizes_stay_on_the_scales() {
        let root = std::path::Path::new(env!("CARGO_MANIFEST_DIR")).join("src");
        let mut files = Vec::new();
        sources(&root, &root, &mut files);
        let mut wrong = Vec::new();
        for (name, source) in &files {
            if !NOT_YET.contains(&name.as_str()) {
                wrong.extend(off_scale(source, 1).into_iter().map(|w| format!("{name}:{w}")));
            }
        }
        let shared: Vec<&(String, String)> = files.iter().filter(|(name, _)| name == "pieces.rs" || name == "controls.rs").collect();
        for name in SHARED {
            let (file, (body, line)) = shared
                .iter()
                .find_map(|(file, source)| function(source, name).map(|f| (file, f)))
                .unwrap_or_else(|| panic!("pieces.rs and controls.rs have no fn {name}"));
            wrong.extend(off_scale(body, line).into_iter().map(|w| format!("{file}:{w} (fn {name})")));
        }
        for name in NOT_YET {
            assert!(files.iter().any(|(f, _)| f == name), "{name} is gone: take it off NOT_YET");
        }
        assert!(wrong.is_empty(), "sizes off the scales in theme.rs; use its names:\n{}", wrong.join("\n"));
    }

    /// Each text size or line height of `source` not set from the theme's pairs, as "line: why". A
    /// size is set with `Typeset` (`.type_md()`), which sets its line height with it; a
    /// `.line_height(px(theme::LINE_*))` after it overrides the pair and says why on its line
    /// (`// looser:`, `// tighter:`, `// shares`). `header_text` and `ButtonSize::typeset` set both
    /// from the names they are given. A line that says `// scale:` and why is left alone.
    fn loose_type(source: &str) -> Vec<String> {
        let setters: Vec<(usize, usize)> =
            ["header_text", "typeset"].iter().filter_map(|name| function(source, name)).map(|(body, at)| (at, at + body.lines().count())).collect();
        let mut found = Vec::new();
        for (n, line) in source.lines().enumerate().map(|(n, line)| (n + 1, line)) {
            if line.contains("// scale:") || setters.iter().any(|&(from, to)| (from..to).contains(&n)) {
                continue;
            }
            if line.contains(".text_size(") {
                found.push(format!("{n}: a text size set alone; use the Typeset pair, .type_md()"));
            }
            for (at, _) in line.match_indices(".line_height(") {
                let arg = &line[at + 13..];
                if arg.starts_with(')') {
                    continue; // `window.line_height()` reads the line height; it sets nothing
                }
                if !["px(theme::LINE_", "px(crate::theme::LINE_", "px(theme::line_beside("].iter().any(|named| arg.starts_with(named)) {
                    found.push(format!("{n}: a line height not named LINE_*"));
                } else if !["// looser:", "// tighter:", "// shares"].iter().any(|why| line.contains(why)) {
                    found.push(format!("{n}: a line height that overrides its size's pair says why"));
                }
            }
            for short in [".text_xs()", ".text_sm()", ".text_base()", ".text_lg()", ".text_xl()", ".text_2xl()", ".text_3xl()"] {
                if line.contains(short) {
                    found.push(format!("{n}: GPUI's {short} is off the scale; use the Typeset pair"));
                }
            }
        }
        found
    }

    #[test]
    fn text_takes_its_size_and_line_height_from_the_theme_together() {
        let root = std::path::Path::new(env!("CARGO_MANIFEST_DIR")).join("src");
        let mut files = Vec::new();
        sources(&root, &root, &mut files);
        let wrong: Vec<String> = files
            .iter()
            .filter(|(name, _)| name != "theme.rs")
            .flat_map(|(name, source)| loose_type(source).into_iter().map(move |w| format!("{name}:{w}")))
            .collect();
        assert!(wrong.is_empty(), "text sizes and line heights come from theme.rs in pairs:\n{}", wrong.join("\n"));
    }

    #[test]
    fn loose_type_is_found_and_pairs_pass() {
        let source = [
            "div().text_size(px(14.))", // scale: the sample's own off-scale size
            ".line_height(relative(1.5))",
            ".text_size(px(size))",
            ".line_height(px(theme::TEXT_MARK))",
            ".text_sm()",
            ".text_size(px(theme::TEXT_SM))",
            ".type_md().line_height(px(theme::LINE_LG))",
            ".type_md().line_height(px(theme::LINE_LG)) // looser: a comment reads as a paragraph",
            ".type_sm()",
            "let h = window.line_height();",
            ".line_height(px(ROW)) // scale: a diff row keeps its height",
            "fn header_text(size: f32) {",
            "    x.text_size(px(size)).line_height(px(theme::LINE_TITLE) + delta)",
            "}",
        ]
        .join("\n");
        let found: Vec<String> = loose_type(&source).iter().map(|w| w.split(':').next().unwrap().to_string()).collect();
        assert_eq!(found, ["1", "2", "3", "4", "5", "6", "7"]);
    }

    /// The weights the app's styles ask for, each with a shipped file: anything else would draw
    /// the nearest file silently.
    const WEIGHTS: &[&str] = &["NORMAL", "MEDIUM", "SEMIBOLD"];

    /// Each weight of `source` off the decided set, and each weight that changes with a condition
    /// (a state shown by weight), as "line: why". A line that says `// weight:` and why is left alone.
    fn loose_weights(source: &str) -> Vec<String> {
        let mut found = Vec::new();
        for (n, line) in source.lines().enumerate().map(|(n, line)| (n + 1, line)) {
            if line.contains("// weight:") {
                continue;
            }
            for (at, _) in line.match_indices("FontWeight::") {
                let name: String = line[at + 12..].chars().take_while(|c| c.is_ascii_uppercase() || *c == '_').collect();
                if !WEIGHTS.contains(&name.as_str()) {
                    found.push(format!("{n}: FontWeight::{name} is not shipped; use NORMAL, MEDIUM or SEMIBOLD"));
                }
            }
            if line.contains("FontWeight(") || line.contains(".font_bold()") {
                found.push(format!("{n}: a weight by number; use NORMAL, MEDIUM or SEMIBOLD"));
            }
            // `.when(hot, |d| d.font_weight(..))` and `font_weight(if ..)`: the weight is the state.
            let lone = line.match_indices("| d.font_weight(FontWeight::").any(|(at, _)| {
                let rest = &line[at + 28..];
                rest.find(')').is_some_and(|close| rest[close..].starts_with("))"))
            });
            if lone || line.contains("font_weight(if ") {
                found.push(format!("{n}: a state shown by a change of weight; a role has one weight"));
            }
        }
        found
    }

    #[test]
    fn every_role_keeps_one_shipped_weight() {
        let root = std::path::Path::new(env!("CARGO_MANIFEST_DIR")).join("src");
        let mut files = Vec::new();
        sources(&root, &root, &mut files);
        let mut wrong: Vec<String> = files
            .iter()
            .filter(|(name, _)| name != "theme.rs")
            .flat_map(|(name, source)| loose_weights(source).into_iter().map(move |w| format!("{name}:{w}")))
            .collect();
        // The font files are exactly the weights asked for: no file nothing draws with.
        let (body, _) = function(&files.iter().find(|(name, _)| name == "theme.rs").unwrap().1, "fonts").unwrap();
        let shipped: Vec<&str> = body.match_indices("fonts/").map(|(at, _)| &body[at + 6..at + 6 + body[at + 6..].find('.').unwrap()]).collect();
        if shipped != ["Inter-Regular", "Inter-Medium", "Inter-SemiBold", "InterDisplay-SemiBold"] {
            wrong.push(format!("theme.rs: fonts() ships {shipped:?}; ship the weights the styles ask for and no other"));
        }
        assert!(wrong.is_empty(), "weights off the decided set:\n{}", wrong.join("\n"));
    }

    #[test]
    fn loose_weights_are_found_and_the_set_passes() {
        let source = [
            ".font_weight(FontWeight::BOLD)",
            ".font_weight(FontWeight(650.))",
            ".when(hot, |d| d.font_weight(FontWeight::SEMIBOLD))",
            ".font_weight(if on { FontWeight::SEMIBOLD } else { FontWeight::MEDIUM })",
            ".font_weight(FontWeight::MEDIUM)",
            ".when(top, |d| d.bg(x).font_weight(FontWeight::SEMIBOLD).text_color(y))",
            ".when(hot, |d| d.font_weight(FontWeight::SEMIBOLD)) // weight: a sample that says why",
        ]
        .join("\n");
        let found: Vec<String> = loose_weights(&source).iter().map(|w| w.split(':').next().unwrap().to_string()).collect();
        assert_eq!(found, ["1", "2", "3", "4"]);
    }

    /// The functions that set DISPLAY: the title helpers, the tile figure, `header_text` (which
    /// lines a title up with the page title), the pull request's linked title that picks it by size,
    /// and the text field that edits a title.
    const DISPLAY_IN: &[&str] = &["title_xl", "title_page", "figure", "header_text", "linked_title", "render"];

    /// The functions that set MONO, each drawing what a person copies or types exactly. A new use
    /// adds its function here, or draws through `mono(..)` or `short_id(..)`.
    const MONO_IN: &[&str] = &[
        // The shared pieces, and a loading shimmer that keeps a figure's width.
        "mono", "short_id", "fact_runs", "scramble", "header_text",
        // Diffs, code, logs, console output and a command an agent runs.
        "diff_row", "row_frame", "shift", "console", "console_panel", "log", "log_panel", "output_rows", "rich_view", "draw_prose",
        "styled", "styled_runs", "render", "change_viewer", "line", "review", "said", "agent_notes", "note_line", "run_row",
        "agent_side", "editor", "checks_tab", "pair_rows",
        // Paths and file names.
        "conflict_card", "conflict_files_list", "file_row", "fork_commits", "fork_unread", "heading", "new_project", "page",
        "link_preview", "web_link_preview", "also_starts", "fork_ask", "build_card",
        // Hashes, branch names, task and queue ids, container names.
        "note_row", "branch_menu", "branch_delete_ask", "branch_info", "branch_label", "worktree_title", "preview_heading", "card",
        "detail", "row",
        // Host names, addresses, ports and services.
        "diagram", "blocked_panel", "record_panel", "review_row", "review_part_as", "change_lines", "service_ports", "settings_preview", "table_row", "throughput",
        "open_button", "running_list",
    ];

    /// The name of the function each line of `source` is in: the innermost `fn` above it whose
    /// closing brace, at the `fn`'s own indentation, has not come yet.
    fn enclosing(source: &str) -> Vec<Option<&str>> {
        let mut out = Vec::new();
        let mut open: Vec<(usize, &str)> = Vec::new();
        for line in source.lines() {
            let indent = line.len() - line.trim_start().len();
            let head = line.trim_start().trim_start_matches("pub ").trim_start_matches("pub(crate) ").trim_start_matches("pub(super) ");
            if let Some(rest) = head.strip_prefix("fn ").filter(|_| !line.trim_end().ends_with(';')) {
                open.push((indent, &rest[..rest.find(['(', '<']).unwrap_or(rest.len())]));
            }
            out.push(open.last().map(|&(_, name)| name));
            if line.trim() == "}" {
                open.retain(|&(at, _)| at != indent);
            }
        }
        out
    }

    /// Each line of `source` that sets the display or mono family outside the functions allowed to,
    /// names a family by its text, or writes a feature set, as "line: why". The families and the
    /// feature sets are named once, in theme.rs.
    fn loose_families(source: &str) -> Vec<String> {
        let imports_mono = source.lines().any(|l| l.starts_with("use crate::theme::{") && l.contains(" MONO"));
        let word = |line: &str, name: &str| {
            line.match_indices(name).any(|(at, _)| {
                let before = line[..at].chars().next_back();
                let after = line[at + name.len()..].chars().next();
                let qualified = line[..at].ends_with("theme::");
                (qualified || !before.is_some_and(|c| c.is_alphanumeric() || c == '_' || c == ':'))
                    && !after.is_some_and(|c| c.is_alphanumeric() || c == '_')
                    && (qualified || name != "MONO" || imports_mono)
            })
        };
        let mut found = Vec::new();
        for ((n, line), inside) in source.lines().enumerate().map(|(n, l)| (n + 1, l)).zip(enclosing(source)) {
            let code = line.split("//").next().unwrap_or("");
            if line.trim_start().starts_with("use ") || code.trim().is_empty() {
                continue;
            }
            let inside = inside.unwrap_or("");
            // A title helper that takes the family: the line passes it on.
            let passed = code.contains("header_text(");
            if word(code, "DISPLAY") && !DISPLAY_IN.contains(&inside) && !passed {
                found.push(format!("{n}: the display face outside a title; use title_xl() or title_page()"));
            }
            if word(code, "MONO") && !MONO_IN.contains(&inside) && !passed {
                found.push(format!("{n}: the mono face outside its functions; use mono(..) or short_id(..)"));
            }
            if ["\"Menlo\"", "\"Inter\"", "\"Inter Display\"", ".SystemUIFont", "FontFeatures("].iter().any(|t| code.contains(t)) {
                found.push(format!("{n}: a family or feature set named outside theme.rs"));
            }
        }
        found
    }

    #[test]
    fn mono_and_display_stay_in_their_functions() {
        let root = std::path::Path::new(env!("CARGO_MANIFEST_DIR")).join("src");
        let mut files = Vec::new();
        sources(&root, &root, &mut files);
        let wrong: Vec<String> = files
            .iter()
            .filter(|(name, _)| name != "theme.rs")
            .flat_map(|(name, source)| loose_families(source).into_iter().map(move |w| format!("{name}:{w}")))
            .collect();
        assert!(wrong.is_empty(), "families outside their roles:\n{}", wrong.join("\n"));
    }

    #[test]
    fn loose_families_are_found_and_allowed_ones_pass() {
        let source = [
            "use crate::theme::{self, MONO};",
            "fn label_row() {",
            "    div().font_family(MONO)",
            "}",
            "fn settings_sheet() {",
            "    div().font_family(theme::DISPLAY)",
            "    div().font_family(\"Menlo\")",
            "    FontFeatures(Arc::new(vec![]))",
            "    if kind & md::MONO != 0 {}",
            "}",
            "pub fn mono() {",
            "    div().font_family(MONO)",
            "}",
            "pub fn figure() {",
            "    div().font_family(DISPLAY)",
            "}",
        ]
        .join("\n");
        let found: Vec<String> = loose_families(&source).iter().map(|w| w.split(':').next().unwrap().to_string()).collect();
        assert_eq!(found, ["3", "6", "7", "8"]);
    }

    /// Each `.opacity(` in `source` used as a state, as "line: text". Left alone: a shadow or scrim
    /// color (`black()`/`white()`), a reveal that goes from 0 to 1 on group hover, and a line that
    /// says `// opacity:` and why (a chart fill, a fade in motion, a drag preview).
    fn opacity_states(source: &str) -> Vec<String> {
        source
            .lines()
            .enumerate()
            .filter(|(_, line)| line.contains(".opacity("))
            .filter(|(_, line)| {
                let rest = line.replace("black().opacity(", "").replace("white().opacity(", "");
                let rest = rest.replace(".opacity(0.)", "").replace("s.opacity(1.)", "");
                rest.contains(".opacity(") && !line.contains("// opacity:")
            })
            .map(|(n, line)| format!("{}: {}", n + 1, line.trim()))
            .collect()
    }

    #[test]
    fn no_control_or_card_fades_with_opacity() {
        let root = std::path::Path::new(env!("CARGO_MANIFEST_DIR")).join("src");
        let mut files = Vec::new();
        sources(&root, &root, &mut files);
        let mut wrong = Vec::new();
        for (name, source) in &files {
            if name.starts_with("views/") || name == "controls.rs" || name == "ui.rs" || name.starts_with("ui/") {
                wrong.extend(opacity_states(source).into_iter().map(|w| format!("{name}:{w}")));
            }
        }
        assert!(wrong.is_empty(), "pressed, disabled, quiet and done are fills and colors, not opacity:\n{}", wrong.join("\n"));
    }

    #[test]
    fn opacity_states_are_found_and_shadows_and_reveals_pass() {
        let source = ".active(|s| s.opacity(0.78))\ncolor: gpui::black().opacity(0.5),\n.opacity(0.)\n.group_hover(\"g\", |s| s.opacity(1.))\n.opacity(o) // opacity: the toast fades in";
        assert_eq!(opacity_states(source), ["1: .active(|s| s.opacity(0.78))"]);
    }

    /// Each `white(0.` with a literal alpha in `source`, as "line: text". A line that says
    /// `// wash:` and what it is (a chart grid line, a quote's bar) is left alone.
    fn literal_washes(source: &str) -> Vec<String> {
        source
            .lines()
            .enumerate()
            .filter(|(_, line)| line.contains("white(0.") && !line.contains("// wash:"))
            .map(|(n, line)| format!("{}: {}", n + 1, line.trim()))
            .collect()
    }

    #[test]
    fn white_washes_use_the_theme_names() {
        let root = std::path::Path::new(env!("CARGO_MANIFEST_DIR")).join("src");
        let mut files = Vec::new();
        sources(&root, &root, &mut files);
        let mut wrong = Vec::new();
        for (name, source) in files.iter().filter(|(name, _)| name != "theme.rs") {
            wrong.extend(literal_washes(source).into_iter().map(|w| format!("{name}:{w}")));
        }
        assert!(
            wrong.is_empty(),
            "white washes with a literal alpha; use the name in theme.rs whose meaning fits, or say `// wash:` and what it is:\n{}",
            wrong.join("\n")
        );
    }

    #[test]
    fn literal_washes_are_found_and_named_or_said_ones_pass() {
        let source = ".hover(|s| s.bg(theme::white(0.05)))\n.bg(theme::wash_hover())\n.bg(theme::white(0.018)) // wash: a weekend's band\ntheme::white(opacity)";
        assert_eq!(literal_washes(source), ["1: .hover(|s| s.bg(theme::white(0.05)))"]);
    }

    /// The verbs that make "coop <verb>" a sentence about the tool rather than a command
    /// (`coop up`, `coop approve`).
    const TOOL_VERBS: &[&str] = &[
        "is", "was", "has", "had", "will", "would", "could", "can", "cannot", "did", "does", "saved", "said", "reads",
        "read", "adds", "added", "keeps", "kept", "runs", "ran", "needs", "asks", "asked", "refused", "failed", "wrote",
        "writes", "starts", "started", "stops", "stopped", "checks", "checked", "builds", "built", "downloads",
        "creates", "created", "opens", "shows", "removes", "removed", "sets", "uses", "gave", "printed", "merges",
        "reports",
    ];

    /// Each line of `source` with a string that starts a sentence about the tool with lower-case
    /// "coop <verb>", as "line: text". The app's own messages write co:op. Left alone: a comment line,
    /// and a line that says `// name:` and why (a quoted command, coop's own words).
    fn lower_case_tool_sentences(source: &str) -> Vec<String> {
        let starts_sentence = |line: &str, at: usize| line[..at].ends_with('"') || line[..at].ends_with(". ");
        source
            .lines()
            .enumerate()
            .filter(|(_, line)| !line.trim_start().starts_with("//") && !line.contains("// name:"))
            .filter(|(_, line)| {
                TOOL_VERBS.iter().any(|verb| {
                    let needle = format!("coop {verb}");
                    line.match_indices(&needle).any(|(at, _)| {
                        let next = line[at + needle.len()..].chars().next();
                        starts_sentence(line, at) && !next.is_some_and(|c| c.is_alphanumeric() || c == '_' || c == '-')
                    })
                })
            })
            .map(|(n, line)| format!("{}: {}", n + 1, line.trim()))
            .collect()
    }

    /// Each string literal in `source` as (first line, last line, text as written), lines from 0.
    /// Comments, char literals and lifetimes are skipped.
    fn literals(source: &str) -> Vec<(usize, usize, &str)> {
        let b = source.as_bytes();
        let (mut out, mut i, mut line) = (Vec::new(), 0, 0);
        let mut close = |from: usize, open: usize, end: usize, line: &mut usize| {
            let last = *line + source[from..end].matches('\n').count();
            out.push((*line, last, &source[open..end]));
            *line = last;
        };
        while i < b.len() {
            let word_before = i > 0 && (b[i - 1].is_ascii_alphanumeric() || b[i - 1] == b'_');
            match b[i] {
                b'\n' => (line, i) = (line + 1, i + 1),
                b'/' if b.get(i + 1) == Some(&b'/') => i += source[i..].find('\n').unwrap_or(b.len() - i),
                b'/' if b.get(i + 1) == Some(&b'*') => {
                    let end = i + source[i..].find("*/").map_or(b.len() - i, |e| e + 2);
                    line += source[i..end].matches('\n').count();
                    i = end;
                }
                b'\'' => {
                    let rest = &source[i + 1..];
                    let char_len = if rest.starts_with('\\') { rest[2..].find('\'').map(|e| e + 3) } else {
                        rest.chars().next().filter(|c| rest[c.len_utf8()..].starts_with('\'')).map(|c| c.len_utf8() + 1)
                    };
                    i += 1 + char_len.unwrap_or(0);
                }
                b'r' if !word_before && matches!(b.get(i + 1), Some(b'"' | b'#')) => {
                    let hashes = b[i + 1..].iter().take_while(|&&c| c == b'#').count();
                    if b.get(i + 1 + hashes) != Some(&b'"') {
                        i += 1;
                        continue;
                    }
                    let (open, end_mark) = (i + 2 + hashes, format!("\"{}", "#".repeat(hashes)));
                    let end = open + source[open..].find(&end_mark).unwrap();
                    close(i, open, end, &mut line);
                    i = end + end_mark.len();
                }
                b'"' => {
                    let mut j = i + 1;
                    while b[j] != b'"' {
                        j += if b[j] == b'\\' { 2 } else { 1 };
                    }
                    close(i, i + 1, j, &mut line);
                    i = j + 1;
                }
                _ => i += 1,
            }
        }
        out
    }

    /// Each string literal of `source` that writes the name as "Coop", as "line: text". The app
    /// writes co:op, also at the start of a sentence. Left alone: the `Coop-Task:` trailer, and a
    /// literal whose last line, or the line above its first, says `// name:` and why (coop's own
    /// words, the commit subject coop writes, a path).
    fn capital_names(source: &str) -> Vec<String> {
        let lines: Vec<&str> = source.lines().collect();
        let said = |n: usize| lines.get(n).is_some_and(|l| l.contains("// name:"));
        literals(source)
            .into_iter()
            .filter(|&(first, last, text)| {
                text.match_indices("Coop").any(|(at, _)| { // name: the word the test looks for
                    let before = text[..at].chars().rev().take(2).collect::<Vec<_>>();
                    let escape = before.len() == 2 && before[1] == '\\';
                    let joined = before.first().is_some_and(|c| c.is_alphanumeric() || *c == '_') && !escape;
                    let after = text[at + 4..].chars().next();
                    !joined && !after.is_some_and(|c| c.is_alphanumeric() || c == '_' || c == '-')
                }) && !said(last)
                    && !(first > 0 && said(first - 1))
            })
            .map(|(first, _, _)| format!("{}: {}", first + 1, lines[first].trim()))
            .collect()
    }

    #[test]
    fn the_apps_sentences_write_co_op_in_lower_case() {
        let root = std::path::Path::new(env!("CARGO_MANIFEST_DIR")).join("src");
        let mut files = Vec::new();
        sources(&root, &root, &mut files);
        let wrong: Vec<String> = files
            .iter()
            .flat_map(|(name, source)| {
                lower_case_tool_sentences(source).into_iter().chain(capital_names(source)).map(move |w| format!("{name}:{w}"))
            })
            .collect();
        assert!(wrong.is_empty(), "the app's sentences write co:op, never Coop; a command stays `coop up`:\n{}", wrong.join("\n")); // name: the test's message
    }

    /// A count or a cost is the number the app has: `.agent/kb/rules/gui-numbers-carry-no-doubt-signs.md`.
    #[test]
    fn no_number_carries_an_at_least_sign() {
        let root = std::path::Path::new(env!("CARGO_MANIFEST_DIR")).join("src");
        let mut files = Vec::new();
        sources(&root, &root, &mut files);
        let wrong: Vec<String> = files
            .iter()
            .flat_map(|(name, source)| {
                source.lines().enumerate().filter(|(_, line)| line.contains('\u{2265}')).map(move |(i, line)| format!("{name}:{}: {}", i + 1, line.trim()))
            })
            .collect();
        assert!(wrong.is_empty(), "show the number the app has, with no at-least sign:\n{}", wrong.join("\n"));
    }

    #[test]
    fn capital_names_are_found_and_kept_ones_pass() {
        // name: the sample below writes the name on purpose
        let source = "warn(\"Coop saved nothing.\")\nsay(\"Done.\\nCoop is idle\")\n\"Coop-Task: x\"\nlet c = 'C'; // Coop\nlet s = \"a \\\n  Coop b\";\n\"Set up Coop\" // name: the commit subject\nItem::Coop(x)\n\"co:op is\"";
        assert_eq!(capital_names(source), ["1: warn(\"Coop saved nothing.\")", "2: say(\"Done.\\nCoop is idle\")", "5: let s = \"a \\"]); // name: the sample's expected lines
    }

    /// The calls whose string arguments are a command or what a person copies, never a sentence.
    const COMMAND_CALLS: &[&str] = &["command_tip(", "FactText::Mono(", "Command::new(", ".arg(", ".args(", "mono(", "short_id("];

    /// Each string literal of `source` that is one of the app's sentences and writes a typewriter
    /// mark where type has its own, as "line: text (why)": three dots for "…", a straight
    /// apostrophe for "’", straight quotes around a name for “ ”, "->" for "→", "x" between figures
    /// for "×", and a plain space between a number and its unit. Left alone: a literal that is no
    /// sentence (no space, or it starts with `-`, `/`, `{`, `[`, `<` or `http`), a raw string, an
    /// argument of a command call, a command in backticks, and a literal whose last line, or
    /// the line above its first, says `// text:` and why (written for an agent, git's own words, a
    /// shell command, YAML).
    fn straight_marks(source: &str) -> Vec<String> {
        let lines: Vec<&str> = source.lines().collect();
        let said = |n: usize| lines.get(n).is_some_and(|l| l.contains("// text:"));
        // A file's test module, at its end, holds samples and expectations, not the app's sentences.
        let ends_tests = (0..lines.len())
            .find(|&n| lines[n].trim() == "#[cfg(test)]" && lines.get(n + 1).is_some_and(|l| l.trim_start().trim_start_matches("pub(crate) ").trim_start_matches("pub ").starts_with("mod ")))
            .unwrap_or(lines.len());
        literals(source)
            .into_iter()
            .filter(|&(first, last, _)| first < ends_tests && !said(last) && !(first > 0 && said(first - 1)))
            .filter(|&(first, _, text)| {
                let at = text.as_ptr() as usize - source.as_ptr() as usize;
                let raw = source[..at].trim_end_matches(['"', '#']).ends_with('r');
                let line = lines[first];
                text.contains(' ')
                    && !raw
                    && !["-", "/", "{", "[", "<", "http"].iter().any(|s| text.starts_with(s))
                    && !(text.starts_with('`') && text.ends_with('`'))
                    && !COMMAND_CALLS.iter().any(|c| line.contains(c))
            })
            .filter_map(|(first, _, text)| {
                // A command in backticks inside a sentence is what a person types: it keeps its marks.
                let text: String = text.split('`').step_by(2).collect::<Vec<_>>().join(" ");
                let c: Vec<char> = text.chars().collect();
                let letter = |i: usize| c.get(i).is_some_and(|c| c.is_alphabetic());
                let digit = |i: usize| c.get(i).is_some_and(|c| c.is_ascii_digit());
                let apostrophe = (0..c.len()).any(|i| {
                    c[i] == '\'' && i > 0 && (letter(i - 1) || c[i - 1] == '}') && (letter(i + 1) || (c[i - 1] == 's' && c.get(i + 1).is_none_or(|n| *n == ' ')))
                });
                let unit = |i: usize| {
                    ["B", "kB", "MB", "GB", "TB", "ms", "s", "min"].iter().any(|u| {
                        let rest: String = c[i..].iter().take(u.len() + 1).collect();
                        rest.starts_with(u) && !rest[u.len()..].starts_with(|n: char| n.is_alphanumeric())
                    })
                };
                let why = if text.contains("...") {
                    "write … for three dots"
                } else if apostrophe {
                    "write ’ for an apostrophe"
                } else if text.contains("\\\"") {
                    "write “ and ” around a name"
                } else if text.contains("->") {
                    "write → for an arrow"
                } else if (1..c.len().saturating_sub(1)).any(|i| c[i] == 'x' && (digit(i - 1) || c[i - 1] == '}') && (digit(i + 1) || c[i + 1] == '{')) {
                    "write × between figures"
                } else if (1..c.len()).any(|i| c[i] == ' ' && (digit(i - 1) || c[i - 1] == '}') && unit(i + 1)) {
                    "a number keeps its unit with a non-breaking space"
                } else if (2..c.len()).any(|i| c[i - 2] != ' ' && c[i - 1] == ' ' && c[i] == ' ' && (c.get(i + 1).is_some_and(|k| "⌘⌥⇧⌃⏎⎋".contains(*k)) || c[i + 1..].starts_with(&['E', 's', 'c']))) {
                    "keys stay on the line of their words: join them with \\u{a0}\\u{a0}"
                } else {
                    return None;
                };
                Some(format!("{}: {} ({why})", first + 1, lines[first].trim()))
            })
            .collect()
    }

    #[test]
    fn the_apps_sentences_use_real_punctuation() {
        let root = std::path::Path::new(env!("CARGO_MANIFEST_DIR")).join("src");
        let mut files = Vec::new();
        sources(&root, &root, &mut files);
        // Simulated data and the window checks stand for what agents, projects and git write.
        let skip = |name: &str| name == "theme.rs" || name == "demo.rs" || name == "selftest.rs" || name == "probes.rs" || name.ends_with("tests.rs");
        let wrong: Vec<String> = files
            .iter()
            .filter(|(name, _)| !skip(name))
            .flat_map(|(name, source)| straight_marks(source).into_iter().map(move |w| format!("{name}:{w}")))
            .collect();
        assert!(wrong.is_empty(), "typewriter marks in the app's sentences; a literal that must keep them says `// text:` and why:\n{}", wrong.join("\n"));
    }

    #[test]
    fn straight_marks_are_found_and_kept_ones_pass() {
        let source = [
            r#"say("Don't stop")"#,
            r#"say("the fork's loop")"#,
            r#"say("the agents' steps")"#,
            r#"say(format!("Start {project}'s queue"))"#,
            r#"say(format!("Delete \"{name}\"?"))"#,
            r#"say("Loading the list...")"#,
            r#"say("a -> b")"#,
            r#"say(format!("Size {w}x{h} pixels"))"#,
            r#"say(format!("Only {n} MB free"))"#,
            r#"tip("Goes back  ⌘[")"#,
            "say(\"Don\u{2019}t stop\")",
            "say(format!(\"Delete \u{201c}{name}\u{201d}?\"))",
            r#"say("git diff a...b") // text: a git range"#,
            r#"cmd.arg("--format=%H %s")"#,
            r#"say("{}...{}")"#,
            "say(\"12\u{a0}MB free\")",
            r#"let it = r"it's raw";"#,
            r#"tip("Runs `git log a...b`")"#,
            "#[cfg(test)]",
            "mod tests {",
            r#"say("Don't")"#,
        ]
        .join("\n");
        let found: Vec<String> = straight_marks(&source).iter().map(|w| w.split(':').next().unwrap().to_string()).collect();
        assert_eq!(found, ["1", "2", "3", "4", "5", "6", "7", "8", "9", "10"]);
    }

    /// Words the app's text does not use, each with the reason shown when one comes back.
    const SLIPS: &[(&str, &str)] = &[
        ("click to", "a tooltip says what the control does"),
        ("press to", "a tooltip says what the control does"),
        ("host session", "say outside a box"),
        ("project image", "say sandbox"),
        ("sandbox image", "say sandbox"),
        ("internet access", "say network access"),
        ("loop stage", "a loop has steps"),
        ("a stage", "a loop has steps"),
        ("each stage", "a loop has steps"),
        ("this stage", "a loop has steps"),
        ("the stage", "a loop has steps"),
    ];

    /// Each string literal of `source` that uses a word on SLIPS, or is the label "Retry", as
    /// "line: text (why)". Left alone: a literal whose last line, or the line above its first, says
    /// `// words:` and why (an element id, coop's JSON, a test of the characters themselves).
    fn word_slips(source: &str) -> Vec<String> {
        let lines: Vec<&str> = source.lines().collect();
        let said = |n: usize| lines.get(n).is_some_and(|l| l.contains("// words:"));
        literals(source)
            .into_iter()
            .filter(|&(first, last, _)| !said(last) && !(first > 0 && said(first - 1)))
            .filter_map(|(first, _, text)| {
                let lower = text.to_lowercase();
                let why = if text.trim_end_matches('…') == "Retry" {
                    "name the action: Send again, Check again, Try again"
                } else if text.starts_with("View ") {
                    "a button says Show the …"
                } else {
                    SLIPS.iter().find(|(word, _)| lower.contains(word))?.1
                };
                Some(format!("{}: {} ({why})", first + 1, lines[first].trim()))
            })
            .collect()
    }

    #[test]
    fn the_apps_text_keeps_to_its_words() {
        let root = std::path::Path::new(env!("CARGO_MANIFEST_DIR")).join("src");
        let mut files = Vec::new();
        sources(&root, &root, &mut files);
        let wrong: Vec<String> = files
            .iter()
            .filter(|(name, _)| name != "theme.rs")
            .flat_map(|(name, source)| word_slips(source).into_iter().map(move |w| format!("{name}:{w}")))
            .collect();
        assert!(wrong.is_empty(), "words the app's text does not use; a line that must keep one says `// words:` and why:\n{}", wrong.join("\n"));
    }

    #[test]
    fn word_slips_are_found_and_kept_ones_pass() {
        let source = [
            "button(\"retry\", \"Retry\")",
            "tip(\"Click to open\")",
            "tip(\"Double-press to open\")",
            "\"needs a host session\"",
            "\"Build the Project image\"",
            "\"Waits for this stage\"",
            "\"Internet access\"",
            "\"Retry webhook deliveries\"",
            "button(\"logs\", \"View logs\")",
            "\"Prepare the sandbox\"",
            "\"Stage files or hunks\"",
            "\"project image\" // words: an element id",
        ]
        .join("\n");
        let found: Vec<String> = word_slips(&source).iter().map(|w| w.split(':').next().unwrap().to_string()).collect();
        assert_eq!(found, ["1", "2", "3", "4", "5", "6", "7", "9"]);
    }

    #[test]
    fn lower_case_tool_sentences_are_found_and_commands_pass() {
        let source = "warn(\"coop saved nothing.\")\nsay(\"Approved. coop is done\")\ntip(\"Runs coop up\")\nErr(\"coop failed\")\n\"coop is\" // name: a quoted sentence\nlet x = \"coop isolates\";\n// \"coop is\" in a comment"; // name: the sample itself
        assert_eq!(lower_case_tool_sentences(source), ["1: warn(\"coop saved nothing.\")", "2: say(\"Approved. coop is done\")", "4: Err(\"coop failed\")"]); // name: the sample's expected lines
    }

    #[test]
    fn off_scale_literals_are_found_and_named_sizes_pass() {
        let source = "div().text_size(px(14.)).gap(px(theme::SPACE_8))\n.rounded_l(px(5.)).px(px(12.))\nicon(glyph, 14., c).mt(px(side + 2.))\n.p(px(7.)) // scale: a reason\n.pb(px(90.))\n.line_height(px(18.)).line_height(px(theme::LINE_MD))\n.line_height(px(34.)) // scale: a reason";
        assert_eq!(off_scale(source, 1), ["1: text 14", "2: radius 5", "3: icon 14", "6: line 18"]);
        let (body, line) = function("    fn f(self) {}\na\npub fn f() {\n    x\n}\nb", "f").unwrap();
        assert_eq!((body, line), ("pub fn f() {\n    x\n}\n", 3));
    }
}
