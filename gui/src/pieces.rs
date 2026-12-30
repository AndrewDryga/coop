//! The display pieces every page draws with: icons, notices, tooltips, panels, chips and tags, figures, empty and loading states, and the cards menus and questions float on.

use std::cell::RefCell;
use std::hash::{DefaultHasher, Hash, Hasher};
use std::rc::Rc;
use gpui::prelude::*;
use gpui::{AnyView, App, Div, ElementId, Focusable, FontWeight, Hsla, SharedString, Stateful, Svg, Window, div, px, relative, svg};
use crate::acp::{Speed, Speeds};
use crate::model::*;
use crate::theme::{DISPLAY, MONO, SANS, alpha, tnum};
use crate::ui::*;
use crate::{charts, theme};

/// A meaning's picture, in a state when the caller names one (`Glyph::Sidebar.at(State::Off)`).
pub fn icon(glyph: impl Into<Drawn>, size: f32, color: Hsla) -> Svg {
    svg().path(glyph.into().path()).size(px(size)).flex_none().text_color(color)
}

/// Keep a mark on the first line of a wrapping label, independent of the glyph size.
pub fn first_line_mark(line: f32, mark: impl IntoElement) -> Div {
    div().flex_none().h(px(line)).flex().items_center().child(mark)
}

/// The mark of the company behind an agent. When the agent is not known, the
/// kind of run stands in: a loop, a fork, an editor session or a plain box.
pub fn agent_icon(agent: &str, kind: RunKind, size: f32, color: Hsla) -> Svg {
    match theme::mark(agent) {
        Some(path) => svg().path(path).size(px(size)).flex_none().text_color(color),
        None => icon(
            match kind {
                RunKind::Loop => Glyph::Loop,
                RunKind::Fork => Glyph::Fork,
                RunKind::Editor => Glyph::Editor,
                RunKind::Run | RunKind::Task => Glyph::Run,
            },
            size,
            color,
        ),
    }
}

/// How serious a `notice` is: it sets the icon and the tint.
#[derive(Clone, Copy, PartialEq)]
pub enum Tone {
    /// Something is off or out of date, and the page still works.
    Warn,
    /// Something failed.
    Fail,
    /// Nothing is wrong: where a piece of work stands while the person waits on it.
    Info,
}

impl Tone {
    /// The glyph and color of a tone, in a notice and wherever a line takes a notice's tone.
    pub fn look(self) -> (Glyph, Hsla) {
        match self {
            Tone::Warn => (Glyph::Warning, theme::warning()),
            Tone::Fail => (Glyph::Failed, theme::danger()),
            Tone::Info => (Glyph::Info, theme::cyan()),
        }
    }
}

/// The one way a page says that something is wrong or not complete: a tinted box with an
/// icon, a short title and, when there is more to say, a line under it. Never a bare sentence
/// between other elements. A caller can add a button after it with `.child(...)`.
pub fn notice(tone: Tone, title: impl Into<SharedString>, detail: impl Into<SharedString>) -> Div {
    let (detail, raw) = notice_detail(tone, detail);
    notice_of(tone.look(), title.into(), detail, raw)
}

/// A review reads the same explanation it displays. Raw diagnostics are still
/// only available through the explicit copy action.
pub fn review_notice(tone: Tone, title: impl Into<SharedString>, detail: impl Into<SharedString>) -> Stateful<Div> {
    let title = title.into();
    let (detail, raw) = notice_detail(tone, detail);
    let text = format!("{title}. {detail}");
    notice_of(tone.look(), title.clone(), detail, raw).id(title).role(gpui::Role::Label).aria_value(text)
}

fn notice_detail(tone: Tone, detail: impl Into<SharedString>) -> (SharedString, Option<String>) {
    let detail: SharedString = detail.into();
    // A failure says its cause in plain words. What a program printed stays one press away.
    match tone {
        Tone::Fail => {
            let (says, raw) = plain_error(&detail);
            (SharedString::from(says), raw)
        }
        _ => (detail, None),
    }
}

/// `notice` over a longer text the caller has: "Copy details" copies what `raw` gives when it is
/// pressed. The text can be megabytes of a program's output, so no frame builds it: `of` says which
/// notice this is.
pub fn notice_over(tone: Tone, title: String, detail: String, of: impl Hash, raw: impl Fn() -> String + 'static) -> Div {
    let mut hash = DefaultHasher::new();
    of.hash(&mut hash);
    notice_with(tone.look(), title.into(), detail.into(), Some((hash.finish(), Box::new(raw))))
}

fn notice_of(look: (Glyph, Hsla), title: SharedString, detail: SharedString, raw: Option<String>) -> Div {
    let raw = raw.map(|raw| {
        let mut hash = DefaultHasher::new();
        (title.as_ref(), raw.as_str()).hash(&mut hash);
        (hash.finish(), Box::new(move || raw.clone()) as Box<dyn Fn() -> String>)
    });
    notice_with(look, title, detail, raw)
}

fn notice_with((glyph, color): (Glyph, Hsla), title: SharedString, detail: SharedString, raw: Option<(u64, Box<dyn Fn() -> String>)>) -> Div {
    let copy = raw.map(|(key, raw)| {
        let copied = COPIED.with(|c| c.get().is_some_and(|(k, at)| k == key && at.elapsed() < COPIED_FOR));
        div().flex().child(
            crate::controls::quiet_link(("notice-details", key), if copied { "Copied" } else { "Copy details" }, ButtonSize::SMALL)
                .tipped("Copies the full message, to paste into a report or to an agent.")
                .on_click(move |_, _, cx| {
                    cx.write_to_clipboard(gpui::ClipboardItem::new_string(crate::model::copied(&crate::model::without_codes(&raw()))));
                    COPIED.with(|c| c.set(Some((key, std::time::Instant::now()))));
                    cx.refresh_windows();
                    cx.spawn(async move |cx| {
                        cx.background_executor().timer(COPIED_FOR).await;
                        let _ = cx.update(|cx| cx.refresh_windows());
                    })
                    .detach();
                }),
        )
    });
    let mark = first_line_mark(theme::LINE_BASE, icon(glyph, theme::ICON_SM, color));
    let heading = div().type_base().font_weight(FontWeight::MEDIUM).text_color(theme::text()).child(title);
    #[cfg(all(test, feature = "shots", debug_assertions))]
    let (mark, heading) = (mark.debug_selector(|| "notice-mark".into()), heading.debug_selector(|| "notice-title".into()));
    div()
        .flex_none()
        .px(px(theme::SPACE_12))
        .py(px(theme::SPACE_8))
        .flex()
        .items_start()
        .gap(px(theme::SPACE_8))
        .rounded(px(theme::RADIUS_10))
        .bg(theme::tint_bg(color))
        .border_1()
        .border_color(theme::tint_border(color))
        .font_family(SANS)
        // Center the whole message beside actions, even when the title is shorter than a button.
        .child(
            div().flex_1().min_w_0().flex().items_start().gap(px(theme::SPACE_8))
                .child(mark)
                .child(
                    div()
                        .flex_1()
                        .min_w_0()
                        .flex()
                        .flex_col()
                        .gap(px(theme::SPACE_2))
                        .child(heading)
                        .when(!detail.is_empty(), |d| d.child(div().type_base().text_color(theme::body()).child(detail)))
                        .children(copy),
                ),
        )
}

#[cfg(all(test, feature = "shots", debug_assertions))]
#[test]
fn notice_mark_tracks_the_first_line_beside_taller_actions() {
    struct Sample(bool);
    impl Render for Sample {
        fn render(&mut self, _: &mut Window, _: &mut gpui::Context<Self>) -> impl IntoElement {
            let (title, detail) = if self.0 { ("Two\nlines", "A reason") } else { ("One line", "") };
            div().flex().items_start().child(
                notice(Tone::Warn, title, detail).w(px(360.)).items_center().child(button("open", "Open", false)),
            )
        }
    }
    let mut app = gpui::TestAppContext::single();
    for multiline in [false, true] {
        let (_, cx) = app.add_window_view(|_, _| Sample(multiline));
        cx.update(|window, cx| window.draw(cx).clear(cx));
        let mark = cx.debug_bounds("notice-mark").unwrap();
        let title = cx.debug_bounds("notice-title").unwrap();
        assert_eq!(title.size.height > px(theme::LINE_BASE), multiline);
        let offset = mark.center().y - title.top() - px(theme::LINE_BASE / 2.);
        assert!(offset.abs() <= px(1.), "notice mark is off by {offset:?}");
    }
}

/// The details can be megabytes of a program's output: drawing the notice builds none of it, and a
/// press copies it as it is then.
#[cfg(all(test, feature = "shots", debug_assertions))]
#[test]
fn a_notice_builds_its_details_only_when_they_are_copied() {
    use std::{cell::Cell, rc::Rc};
    struct Sample(Rc<Cell<u32>>);
    impl Render for Sample {
        fn render(&mut self, _: &mut Window, _: &mut gpui::Context<Self>) -> impl IntoElement {
            let built = self.0.clone();
            let raw = move || {
                built.set(built.get() + 1);
                format!("the box said\u{1b}[0m {}", built.get())
            };
            div().size_full().child(notice_over(Tone::Warn, "Box build failed".into(), String::new(), "build", raw).debug_selector(|| "notice".into()))
        }
    }
    let mut app = gpui::TestAppContext::single();
    let built = Rc::new(Cell::new(0));
    let (_, cx) = app.add_window_view(|_, _| Sample(built.clone()));
    for _ in 0..3 {
        cx.update(|window, cx| window.draw(cx).clear(cx));
    }
    assert_eq!(built.get(), 0, "a frame built the details");
    // The link is the notice's last line.
    let notice = cx.debug_bounds("notice").unwrap();
    let title = cx.debug_bounds("notice-title").unwrap();
    cx.simulate_click(gpui::point(title.left() + px(20.), notice.bottom() - px(theme::SPACE_8 + 8.)), Default::default());
    assert_eq!((built.get(), cx.read_from_clipboard().and_then(|c| c.text())), (1, Some("the box said 1".into())));
}

/// How long "Copy details" reads "Copied" after a press.
const COPIED_FOR: std::time::Duration = std::time::Duration::from_secs(2);

thread_local! {
    /// The notice whose details were copied last, and when.
    static COPIED: std::cell::Cell<Option<(u64, std::time::Instant)>> = const { std::cell::Cell::new(None) };
}

/// Causes a person can act on, by a phrase the failed program prints.
const KNOWN_ERRORS: &[(&str, &str)] = &[
    ("cannot run gpg", "Git could not run gpg to sign the commit. Install GnuPG, or change the signing setting in Git."),
    ("gpg failed to sign", "gpg could not sign the commit. Check that the signing key in Git’s settings exists and is unlocked."),
    ("Invalid PNG signature", "The picture file is damaged and cannot be shown."),
    ("Format error decoding", "The picture file is damaged and cannot be shown."),
    ("Could not resolve host", "The address could not be reached. Check the network connection."),
    ("Permission denied (publickey)", "The remote refused this Mac’s SSH key."),
    ("Docker attachment ended", "Docker did not start the box."),
    ("Cannot connect to the Docker daemon", "Docker is not running."),
    ("index.lock", "Another Git command is running in this folder. Try again when it ends."),
];

/// Where the words of a program start inside an error co:op put its own words before.
const RAW_MARKS: &[&str] = &["error: ", "fatal: ", "Error: ", "exit status ", "panic: ", "stderr: ", "warning: "];

/// What a failure says in the app, and the full text when that holds more than the app shows.
/// The app never shows a crash trace, a program's raw lines or more than two sentences.
pub fn plain_error(raw: &str) -> (String, Option<String>) {
    let raw = raw.trim();
    if raw.is_empty() {
        return (String::new(), None);
    }
    let full = || Some(raw.to_owned());
    if ["panic:", "SIGSEGV", "goroutine ", "stack backtrace"].iter().any(|m| raw.contains(m)) {
        return ("A co:op program stopped unexpectedly. Try again.".into(), full());
    }
    if let Some((_, says)) = KNOWN_ERRORS.iter().find(|(needle, _)| raw.contains(needle)) {
        return ((*says).into(), full());
    }
    let first = raw.lines().map(str::trim).find(|l| !l.is_empty()).unwrap_or_default();
    let cut = RAW_MARKS.iter().filter_map(|m| first.find(m)).min();
    let mut says = match cut {
        // co:op's own words come first: keep them, and drop what the program added.
        Some(at) if first[..at].trim_end_matches([' ', ':']).chars().count() >= 12 => first[..at].trim_end_matches([' ', ':']).to_owned(),
        // Only the program spoke: its first line without the prefix.
        Some(at) => RAW_MARKS.iter().find_map(|m| first[at..].strip_prefix(m)).unwrap_or(first).trim().to_owned(),
        None => first.to_owned(),
    };
    let long = says.chars().count() > 220;
    if long {
        says = says.chars().take(200).collect::<String>().trim_end().to_owned() + "…";
    }
    if let Some(c) = says.chars().next().filter(|c| c.is_lowercase()) {
        says = c.to_uppercase().collect::<String>() + &says[c.len_utf8()..];
    }
    if !says.ends_with(['.', '…', '?', '!']) {
        says.push('.');
    }
    let more = long || cut.is_some() || raw.lines().filter(|l| !l.trim().is_empty()).count() > 1;
    (says, if more { full() } else { None })
}

#[cfg(test)]
mod plain_error_tests {
    use super::plain_error;

    #[test]
    fn a_crash_trace_is_never_shown() {
        let (says, raw) = plain_error("panic: runtime error: invalid memory address or nil pointer dereference. [signal SIGSEGV: segmentation violation code=0x2 addr=0x0 pc=0x1050a95d8]");
        assert_eq!(says, "A co:op program stopped unexpectedly. Try again.");
        assert!(raw.is_some_and(|r| r.contains("SIGSEGV")));
    }

    #[test]
    fn a_known_cause_is_said_in_plain_words() {
        let (says, raw) = plain_error("Could not sign the commit. Check this Mac’s Git name, email and signing key.: error: cannot run gpg: No such file or directory\nerror: gpg failed to sign the data");
        assert!(says.starts_with("Git could not run gpg"), "{says}");
        assert!(raw.is_some());
        assert_eq!(plain_error("v1.png: Format error decoding Png: Invalid PNG signature.").0, "The picture file is damaged and cannot be shown.");
    }

    #[test]
    fn the_app_words_stay_and_the_program_lines_go_behind_copy() {
        let (says, raw) = plain_error("Could not read the branch list: fatal: not a git repository (or any of the parent directories): .git");
        assert_eq!(says, "Could not read the branch list.");
        assert!(raw.is_some());
        let (says, raw) = plain_error("fatal: unable to access the remote\nhint: try again");
        assert_eq!(says, "Unable to access the remote.");
        assert!(raw.is_some());
    }

    #[test]
    fn a_plain_sentence_is_left_as_it_is() {
        assert_eq!(plain_error("The fork branch changed."), ("The fork branch changed.".to_owned(), None));
        assert_eq!(plain_error("  "), (String::new(), None));
        assert_eq!(plain_error("select files for the commit message"), ("Select files for the commit message.".to_owned(), None));
    }
}

/// The narrowest a confirm card's words get before its buttons move under them.
const CONFIRM_WORDS: f32 = 240.;

/// The one way a page asks before an action: the question, what the action does or loses, then
/// Cancel and the button that acts, last. `Tone::Fail` is for an action that destroys work: the
/// card stays neutral and its red button is the only red (owner, 2026-12-18). `Tone::Warn` tints
/// it in the waits-for-you color, as a merge's; `Tone::Info` draws it neutral. The caller focuses
/// Cancel on a card that destroys work (`Shell::confirm_focus`), so Return there never destroys
/// anything; a card that loses nothing focuses the button that acts.
pub fn confirm_card(tone: Tone, question: impl Into<SharedString>, detail: Div, cancel: Stateful<Div>, act: Stateful<Div>) -> Div {
    let (bg, border) = match tone {
        Tone::Warn => (theme::tint_bg(theme::attention()), theme::tint_border(theme::attention())),
        Tone::Fail | Tone::Info => (theme::raised(), theme::ring()),
    };
    // It fades in as it opens, so the buttons it moves under the pointer do not jump. Its question
    // tells one card from another.
    let question: SharedString = question.into();
    // The button of a card that destroys work is never where the keyboard lands by itself.
    let act = if tone == Tone::Fail { crate::controls::destroys(act, format!("confirm:{question}")) } else { act };
    let shown = opening(("confirm", question.clone()), OPEN_QUICK);
    div()
        .opacity(shown) // opacity: the question fades in as it opens
        .child(opening_frames().absolute())
        .flex_none()
        .p(px(theme::SPACE_12))
        .flex()
        .items_center()
        .gap(px(theme::SPACE_12))
        .rounded(px(theme::RADIUS_10))
        .bg(bg)
        .border_1()
        .border_color(border)
        .font_family(SANS)
        // In a narrow column the buttons go under the words, at the right.
        .flex_wrap()
        .justify_end()
        .child(
            div()
                .flex_1()
                .min_w(px(CONFIRM_WORDS))
                .flex()
                .flex_col()
                .gap(px(theme::SPACE_2))
                .child(
                    div()
                        .type_base()
                        .font_weight(FontWeight::SEMIBOLD)
                        .text_color(theme::text())
                        .child(question),
                )
                .child(detail.flex().flex_col().gap(px(theme::SPACE_4)).type_base().text_color(theme::body())),
        )
        .child(div().flex_none().flex().items_center().gap(px(theme::SPACE_12)).child(cancel).child(act))
}

/// What a tooltip says, read each time it is drawn, and when it opened.
struct Tip(Rc<dyn Fn(&App) -> SharedString>, std::time::Instant);

/// How wide a tooltip can be.
pub(crate) const TIP: f32 = 340.;

/// A tooltip's padding and border on both sides: what its text has less than the card.
pub(crate) const TIP_INSIDE: f32 = 2. * (theme::SPACE_12 + 1.);

/// The one card everything that floats is drawn on: menus, popovers, the toast, tooltips and
/// dialogs. Raised, with the floating border and shadow; a dialog sheet rounds it to 12.
pub fn float_card() -> Div {
    div()
        .rounded(px(theme::RADIUS_10))
        .bg(theme::raised())
        .border_1()
        .border_color(theme::border_float())
        .shadow(theme::shadow_float())
}

/// A centered dialog's card, such as Settings, About and the shortcuts: a float card rounded like
/// a panel, `width` wide, with the panel's padding.
pub fn sheet(width: f32) -> Div {
    float_card().w(px(width)).p(px(theme::SPACE_24)).rounded(px(theme::RADIUS_12))
}

/// The raised card every tooltip is drawn on.
pub(crate) fn tip_frame() -> Div {
    float_card()
        .max_w(px(TIP))
        .px(px(theme::SPACE_12))
        .py(px(theme::SPACE_6))
        .rounded(px(theme::RADIUS_8))
        .font_family(SANS)
        .type_base()
        .text_color(theme::text())
}

// GPUI puts the tooltip one point from the pointer and can flip it above the cursor.
// Leave the hovered control visible on either side, including near window edges.
fn pointer_gap(card: Div, born: std::time::Instant) -> Div {
    let shown = if charts::still() { 1. } else { eased_open(born.elapsed().as_secs_f32() / OPEN_TIP) };
    div()
        .py(px(theme::SPACE_16))
        .opacity(shown) // opacity: a tooltip fades in as it opens
        .when(shown < 1., |d| d.child(gpui::canvas(|_, window, _| window.request_animation_frame(), |_, _, _, _| {}).absolute().size_0()))
        .child(card)
}

/// A dialog in the middle of the window, over a backdrop of `dim` that fades in with it: the card
/// rises a few points into place as it opens. `key` names the dialog's place, so one dialog that
/// replaces another there does not open again.
pub fn dialog_entry<E: Styled + ParentElement>(key: &'static str, dim: f32, card: E) -> (Hsla, E) {
    let shown = opening(key, OPEN_QUICK);
    let card = card
        .relative()
        .top(px(theme::SPACE_8 * (1. - shown)))
        .opacity(shown) // opacity: a dialog fades in as it opens
        .child(opening_frames().absolute());
    (alpha(theme::bg(), dim * shown), card)
}

/// A tooltip's words and the keys that do the same. A tooltip names its keys after two no-break
/// spaces, as in "Send\u{a0}\u{a0}⏎".
pub(crate) fn tip_parts(text: &SharedString) -> (SharedString, Option<String>) {
    match text.split_once("\u{a0}\u{a0}") {
        Some((says, keys)) => (says.to_string().into(), Some(keys.to_string())),
        None => (text.clone(), None),
    }
}

/// One key of a tooltip: a small outlined cap.
fn key_cap(key: String) -> Div {
    div()
        .h(px(theme::ICON_MD))
        .min_w(px(theme::ICON_MD))
        .px(px(theme::SPACE_4))
        .flex_none()
        .flex()
        .items_center()
        .justify_center()
        .rounded(px(theme::RADIUS_4))
        .border_1()
        .border_color(theme::border_float())
        .bg(theme::wash_hover())
        .type_xs()
        .text_color(theme::body())
        .child(key)
}

/// A tooltip's keys as caps: each modifier and each key in a cap of its own, and any other word
/// ("or", "scroll") as plain quiet text between them.
pub(crate) fn key_caps(keys: &str) -> Div {
    let row = div().flex().items_center().gap(px(theme::SPACE_2)).type_xs().text_color(theme::muted());
    let named = ["Esc", "Tab", "Space", "Return", "Delete"];
    keys.split([' ', '\u{a0}']).filter(|t| !t.is_empty()).fold(row, |row, token| {
        let mods: String = token.chars().take_while(|c| "⌘⌥⌃⇧".contains(*c)).collect();
        let rest = &token[mods.len()..];
        let is_key = !mods.is_empty() || rest.chars().count() == 1 || named.contains(&rest);
        if !is_key {
            return row.child(div().px(px(theme::SPACE_2)).child(token.to_string()));
        }
        let row = mods.chars().fold(row, |row, m| row.child(key_cap(m.to_string())));
        if rest.is_empty() { row } else { row.child(key_cap(rest.to_string())) }
    })
}

/// A tooltip's card with its words and, under them, its keys.
pub(crate) fn tip_body(frame: Div, says: SharedString, keys: Option<String>) -> Div {
    match keys {
        Some(keys) => frame.flex().flex_col().gap(px(theme::SPACE_6)).pb(px(theme::SPACE_8)).child(says).child(key_caps(&keys)),
        None => frame.child(says),
    }
}

impl Render for Tip {
    fn render(&mut self, window: &mut Window, cx: &mut Context<Self>) -> impl IntoElement {
        let text = (self.0)(cx);
        let (says, keys) = tip_parts(&text);
        let wide = wraps(window, &says, FontWeight::NORMAL, TIP - TIP_INSIDE);
        let frame = tip_frame().when(wide, |d| d.w(px(TIP)));
        #[cfg(all(test, feature = "shots", debug_assertions))]
        let frame = frame.debug_selector(|| format!("tip-{text}"));
        let frame = crate::controls::probe(frame, || format!("tip {text}"));
        tip_body(frame, says, keys).map(|card| pointer_gap(card, self.1))
    }
}

/// A control's tooltip: under the pointer as GPUI shows it, and beside the control once the
/// keyboard has rested on it (`Shell::focus_tip`). GPUI opens a tooltip only under the pointer.
pub trait Tipped: Sized {
    fn tipped(self, text: impl Into<SharedString>) -> Self;
    /// `tipped` for a control with a key context name of its own. A control holds one key context,
    /// so `.key_context(name)` beside `.tipped(..)` would lose one of the two.
    fn tipped_in(self, name: &'static str, text: impl Into<SharedString>) -> Self;
    /// `tipped` for a control that a first press arms: `now` gives the words as they are when the
    /// tooltip is drawn, so it never keeps those of before the press. `text` is what it says now.
    fn tipped_live(self, text: impl Into<SharedString>, now: impl Fn(&App) -> SharedString + 'static) -> Self;
}

impl Tipped for Stateful<Div> {
    fn tipped(self, text: impl Into<SharedString>) -> Self {
        let text: SharedString = text.into();
        let base = self.tooltip(tip(text.clone()));
        // Only while the keyboard is in use: the pointer's tooltip needs none of it.
        if crate::controls::keys_in_use() { crate::controls::tip_on_focus(base, text) } else { base }
    }

    fn tipped_in(self, name: &'static str, text: impl Into<SharedString>) -> Self {
        let text: SharedString = text.into();
        let base = self.tooltip(tip(text.clone()));
        if crate::controls::keys_in_use() { crate::controls::tip_on_focus_in(base, name, text) } else { base.key_context(name) }
    }

    fn tipped_live(self, text: impl Into<SharedString>, now: impl Fn(&App) -> SharedString + 'static) -> Self {
        let base = self.tooltip(live_tip(now));
        if crate::controls::keys_in_use() { crate::controls::tip_on_focus(base, text.into()) } else { base }
    }
}

/// What to pass to `.tooltip(..)` for a line of plain text.
pub fn tip(text: impl Into<SharedString>) -> impl Fn(&mut Window, &mut App) -> AnyView + 'static {
    let text: SharedString = text.into();
    live_tip(move |_| text.clone())
}

/// `tip` for a control whose words change under a pointer that stays on it. GPUI keeps the tooltip
/// it was about to open before a press, with the words of that moment.
fn live_tip(says: impl Fn(&App) -> SharedString + 'static) -> impl Fn(&mut Window, &mut App) -> AnyView + 'static {
    let says: Rc<dyn Fn(&App) -> SharedString> = Rc::new(says);
    move |_, cx| cx.new(|_| Tip(says.clone(), std::time::Instant::now())).into()
}

/// What to pass to `.tooltip(..)` for what a control does and the command it runs.
pub fn command_tip(label: &'static str, command: &'static str) -> impl Fn(&mut Window, &mut App) -> AnyView + 'static {
    fact_tip(move || Facts::default().line(vec![FactText::Text(label.into())]).line(vec![FactText::Mono(command.into())]))
}

/// Whether `text` at a tooltip's size, in `weight`, is wider than `room`. GPUI lays a tooltip out at
/// its smallest size, where a text measures as one line however long, then paints it wrapped at the
/// card's width: the wrapped rows painted over what came after. A tooltip whose text wraps is given
/// its width, so the text is measured at that width.
pub(crate) fn wraps(window: &mut Window, text: &SharedString, weight: FontWeight, room: f32) -> bool {
    // The full value of a clamped label can span paragraphs. shape_line
    // accepts only a single line, so give those tips the full wrapping width.
    if text.contains('\n') {
        return true;
    }
    let font = gpui::Font { weight, features: theme::features_ui(), ..gpui::font(SANS) };
    let run = gpui::TextRun { len: text.len(), font, color: theme::text(), background_color: None, underline: None, strikethrough: None };
    window.text_system().shape_line(text.clone(), px(theme::TEXT_BASE), &[run], None).width > px(room)
}

/// A piece of a fact tooltip's line, each drawn in its own color.
#[derive(Clone, Debug, PartialEq)]
pub enum FactText {
    /// A value, in the body color.
    Text(String),
    /// A quiet word, in the muted color.
    Quiet(String),
    /// A short commit id or a path, in mono.
    Mono(String),
    /// Lines added, in green, and lines removed, in red, as diff counts read everywhere.
    Added(u32),
    Removed(u32),
    /// A time: how long ago, then its full date quietly.
    Ago(std::time::SystemTime),
    /// The dot between two facts on one line.
    Dot,
}

impl FactText {
    fn plain(&self) -> String {
        match self {
            FactText::Text(t) | FactText::Quiet(t) | FactText::Mono(t) => t.clone(),
            FactText::Added(n) => format!("+{n}"),
            FactText::Removed(n) => format!("−{n}"),
            FactText::Ago(at) => format!("{} {}", fmt_ago(*at), weekday_time(*at)),
            FactText::Dot => "·".into(),
        }
    }
}

/// One row of a fact tooltip.
#[derive(Clone, Debug, PartialEq)]
pub enum Fact {
    /// A muted label in the label column, then its value: every pair of a card on one grid.
    Pair(String, Vec<FactText>),
    /// A thing in a list: its title bright, then quiet lines under it.
    Item(String, Vec<Vec<FactText>>),
    /// A quiet line across the card.
    Line(Vec<FactText>),
    /// A line with its left part growing, such as a path, and its right part kept whole.
    Spread(Vec<FactText>, Vec<FactText>),
    /// A thin rule between the parts of a card.
    Rule,
}

/// What a tooltip with more than one fact says: an optional small muted heading, an optional
/// bright title, then its rows. Drawn by `fact_tip`, so every such tooltip has one look.
#[derive(Clone, Debug, Default, PartialEq)]
pub struct Facts {
    pub heading: Option<String>,
    pub title: Option<String>,
    pub rows: Vec<Fact>,
}

impl Facts {
    pub fn titled(title: impl Into<String>) -> Self {
        Facts { title: Some(title.into()), ..Facts::default() }
    }

    pub fn pair(mut self, label: impl Into<String>, value: Vec<FactText>) -> Self {
        self.rows.push(Fact::Pair(label.into(), value));
        self
    }

    pub fn line(mut self, line: Vec<FactText>) -> Self {
        self.rows.push(Fact::Line(line));
        self
    }

    /// Lines of "label · value" as pairs, and any other line as a quiet line: the startup steps
    /// and their times, which travel as text to the keyboard's hover card.
    pub fn from_lines(text: &str) -> Self {
        let rows = text
            .lines()
            .map(|l| match l.rsplit_once(" · ") {
                Some((label, value)) => Fact::Pair(label.into(), vec![FactText::Text(value.into())]),
                None => Fact::Line(vec![FactText::Quiet(l.into())]),
            })
            .collect();
        Facts { rows, ..Facts::default() }
    }

    /// Each line as plain text, for the window's self-test.
    pub fn lines(&self) -> Vec<String> {
        let join = |runs: &[FactText]| runs.iter().map(FactText::plain).collect::<Vec<_>>().join(" ");
        let mut out: Vec<String> = self.heading.iter().chain(&self.title).cloned().collect();
        for row in &self.rows {
            match row {
                Fact::Pair(label, value) => out.push(format!("{label} {}", join(value))),
                Fact::Item(title, lines) => {
                    out.push(title.clone());
                    out.extend(lines.iter().map(|l| join(l)));
                }
                Fact::Line(line) => out.push(join(line)),
                Fact::Spread(left, right) => out.push(format!("{} {}", join(left), join(right))),
                Fact::Rule => {}
            }
        }
        out
    }
}

/// How wide a fact tooltip can be, and the room for text inside its padding and border.
const FACT_TIP: f32 = 380.;

const FACT_ROOM: f32 = FACT_TIP - TIP_INSIDE;

/// The gap between the label column and the values, and between the items of a list.
const FACT_COLUMN: f32 = theme::SPACE_12;

fn text_width(window: &mut Window, text: &str, size: f32, weight: FontWeight, family: &'static str) -> f32 {
    let text = SharedString::from(text.to_string());
    // Measured with the features it is drawn with, or a line of figures measures narrower than it paints.
    let font = gpui::Font { weight, features: theme::features_ui(), ..gpui::font(family) };
    let run = gpui::TextRun { len: text.len(), font, color: theme::text(), background_color: None, underline: None, strikethrough: None };
    f32::from(window.text_system().shape_line(text, px(size), &[run], None).width)
}

/// One line of runs, each in its own color. It wraps only in a card given its whole width: at
/// its smallest, where GPUI measures a tooltip, it would break after every run.
fn fact_runs(runs: &[FactText], wrap: bool) -> Div {
    let piece = |t: String, color: Hsla| div().when(wrap, |d| d.min_w_0().max_w_full()).text_color(color).child(t);
    // Set at the top: the mono run's line height puts it on the words' baseline (`theme::line_beside`).
    // A single sentence wraps as text. Flex wrap alone only breaks between runs.
    div().when(runs.len() > 1, |d| d.flex().when(wrap, |d| d.flex_wrap()).items_start().gap_x(px(theme::SPACE_4)))
        .children(runs.iter().map(|r| match r {
            FactText::Text(t) => piece(t.clone(), theme::body()),
            FactText::Quiet(t) => piece(t.clone(), theme::muted()),
            FactText::Mono(t) => {
                piece(t.clone(), theme::body()).font_family(MONO).type_xs().line_height(px(theme::line_beside(MONO, theme::TEXT_XS, (SANS, theme::TEXT_BASE, theme::LINE_BASE)))) // shares the words' baseline
            }
            FactText::Added(n) => piece(format!("+{n}"), theme::success()).font_features(tnum()),
            FactText::Removed(n) => piece(format!("−{n}"), theme::danger()).font_features(tnum()),
            FactText::Ago(at) => div()
                .flex()
                .gap(px(theme::SPACE_4))
                .child(piece(fmt_ago(*at), theme::body()))
                .child(piece(weekday_time(*at), theme::muted())),
            FactText::Dot => piece("·".into(), theme::faint()),
        }))
}

/// The card of a fact tooltip, without the gap to the pointer: also drawn beside a control the
/// keyboard reached.
pub fn fact_card(facts: &Facts, window: &mut Window) -> Div {
    let label_w = facts
        .rows
        .iter()
        .filter_map(|r| if let Fact::Pair(label, _) = r { Some(label) } else { None })
        .map(|l| text_width(window, l, theme::TEXT_SM, FontWeight::NORMAL, SANS))
        .fold(0., f32::max)
        .ceil();
    // GPUI measures a tooltip at its smallest, where a text is one line however long: a card
    // whose text would wrap is given its whole width, so it wraps where it is measured.
    let plain = |runs: &[FactText]| runs.iter().map(FactText::plain).collect::<Vec<_>>().join("  ");
    let wide = facts.title.iter().any(|t| text_width(window, t, theme::TEXT_BASE, FontWeight::MEDIUM, SANS) > FACT_ROOM)
        || facts.rows.iter().any(|r| match r {
            Fact::Pair(_, value) => label_w + FACT_COLUMN + text_width(window, &plain(value), theme::TEXT_SM, FontWeight::NORMAL, SANS) > FACT_ROOM,
            Fact::Item(title, lines) => {
                text_width(window, title, theme::TEXT_BASE, FontWeight::MEDIUM, SANS) > FACT_ROOM
                    || lines.iter().any(|l| text_width(window, &plain(l), theme::TEXT_SM, FontWeight::NORMAL, SANS) > FACT_ROOM)
            }
            Fact::Line(l) => text_width(window, &plain(l), theme::TEXT_SM, FontWeight::NORMAL, SANS) > FACT_ROOM,
            Fact::Spread(..) => true,
            Fact::Rule => false,
        });
    // The added and removed counts of every spread row stand in two columns, each as wide as
    // its longest count, so the counts of a list line up under each other.
    let count_w = |pick: fn(&FactText) -> Option<String>, window: &mut Window| {
        facts
            .rows
            .iter()
            .filter_map(|r| if let Fact::Spread(_, right) = r { Some(right) } else { None })
            .flat_map(|right| right.iter().filter_map(pick))
            .map(|t| text_width(window, &t, theme::TEXT_SM, FontWeight::NORMAL, SANS))
            .fold(0., f32::max)
            .ceil()
    };
    let added_w = count_w(|r| if let FactText::Added(n) = r { Some(format!("+{n}")) } else { None }, window);
    let removed_w = count_w(|r| if let FactText::Removed(n) = r { Some(format!("−{n}")) } else { None }, window);
    let quiet = || div().type_sm();
    let title = |t: &String| div().font_weight(FontWeight::MEDIUM).text_color(theme::text()).child(t.clone());
    tip_frame()
        .max_w(px(FACT_TIP))
        .when(wide, |d| d.w(px(FACT_TIP)))
        .py(px(theme::SPACE_8))
        .flex()
        .flex_col()
        .gap(px(theme::SPACE_4))
        .when_some(facts.heading.as_ref(), |d, h| d.child(quiet().font_weight(FontWeight::MEDIUM).text_color(theme::muted()).child(h.clone())))
        .children(facts.title.as_ref().map(title))
        .children(facts.rows.iter().enumerate().map(|(k, row)| match row {
            Fact::Pair(label, value) => quiet()
                .flex()
                .gap(px(FACT_COLUMN))
                .child(div().w(px(label_w)).flex_none().text_color(theme::muted()).child(label.clone()))
                .child(fact_runs(value, wide).flex_1().min_w_0()),
            // A list's items stand apart from each other; the first sits under the heading.
            Fact::Item(name, lines) => div()
                .when(k > 0, |d| d.pt(px(theme::SPACE_4)))
                .flex()
                .flex_col()
                .gap(px(theme::SPACE_2))
                .child(title(name))
                .children(lines.iter().map(|l| quiet().child(fact_runs(l, wide)))),
            Fact::Line(line) => quiet().child(fact_runs(line, wide)),
            Fact::Spread(left, right) => quiet()
                .flex()
                .gap(px(FACT_COLUMN))
                .child(fact_runs(left, wide).flex_1().min_w_0())
                .child(match right.as_slice() {
                    [FactText::Added(a), FactText::Removed(r)] => div()
                        .flex()
                        .flex_none()
                        .gap(px(theme::SPACE_8))
                        .font_features(tnum())
                        .child(div().w(px(added_w)).flex().justify_end().text_color(theme::success()).child(format!("+{a}")))
                        .child(div().w(px(removed_w)).flex().justify_end().text_color(theme::danger()).child(format!("−{r}"))),
                    _ => fact_runs(right, false).flex_none(),
                }),
            Fact::Rule => div().h(px(1.)).my(px(theme::SPACE_2)).bg(theme::rule()),
        }))
}

struct FactsTip(Facts, std::time::Instant);

impl Render for FactsTip {
    fn render(&mut self, window: &mut Window, _cx: &mut Context<Self>) -> impl IntoElement {
        fact_card(&self.0, window).map(|card| pointer_gap(card, self.1))
    }
}

/// What to pass to `.tooltip(..)` for a tooltip with more than one fact. `facts` is read when
/// the pointer arrives, so a time ago is current, and a caller can keep what it showed for the
/// window's self-test.
pub fn fact_tip(facts: impl Fn() -> Facts + 'static) -> impl Fn(&mut Window, &mut App) -> AnyView + 'static {
    move |_, cx| {
        let facts = facts();
        cx.new(|_| FactsTip(facts, std::time::Instant::now())).into()
    }
}

/// A commit's quiet lines: its short id and when it was written, then what it changed.
fn commit_lines(c: &Shipped) -> Vec<Vec<FactText>> {
    let short: String = c.sha.chars().take(7).collect();
    let mut first = vec![FactText::Mono(short), FactText::Dot, FactText::Ago(c.authored)];
    if c.files > 0 {
        let files = if c.files == 1 { "1 file".to_string() } else { format!("{} files", c.files) };
        first.extend([FactText::Dot, FactText::Quiet(files), FactText::Added(c.added), FactText::Removed(c.removed)]);
    }
    vec![first]
}

/// What to pass to `.tooltip(..)` for a commit: its subject, when it was written and what it
/// changed, its busiest files, who wrote it and where it went. `seen` keeps its card for the
/// window's self-test.
pub fn commit_tip(c: &Shipped, seen: Rc<RefCell<Option<CommitCard>>>) -> impl Fn(&mut Window, &mut App) -> AnyView + 'static {
    let c = c.clone();
    fact_tip(move || {
        let card = c.card();
        *seen.borrow_mut() = Some(card.clone());
        let mut facts = Facts::titled(c.subject.clone());
        let short: String = c.sha.chars().take(7).collect();
        // The total stands on the commit's own line, in the columns the files' counts use.
        let mut first = vec![FactText::Mono(short), FactText::Dot, FactText::Ago(c.authored)];
        if c.files > 0 {
            let files = if c.files == 1 { "1 file".to_string() } else { format!("{} files", c.files) };
            first.extend([FactText::Dot, FactText::Quiet(files)]);
            facts.rows.push(Fact::Spread(first, vec![FactText::Added(c.added), FactText::Removed(c.removed)]));
            facts.rows.push(Fact::Rule);
        } else {
            facts.rows.push(Fact::Line(first));
        }
        // Paths inside this tooltip must be readable without a second hover.
        facts.rows.extend(c.top.iter().map(|f| {
            let counts = match f.counts {
                Some((a, r)) => vec![FactText::Added(a), FactText::Removed(r)],
                None => vec![FactText::Quiet("binary".into())],
            };
            Fact::Spread(vec![FactText::Mono(f.path.clone())], counts)
        }));
        facts.rows.extend(card.more.into_iter().map(|t| Fact::Line(vec![FactText::Quiet(t)])));
        if card.who.is_some() || !card.shipped.is_empty() {
            facts.rows.push(Fact::Rule);
        }
        facts.rows.extend(card.who.into_iter().map(|t| Fact::Line(vec![FactText::Quiet(t)])));
        if !card.shipped.is_empty() {
            facts.rows.push(Fact::Line(vec![FactText::Quiet(card.shipped.join(" · "))]));
        }
        facts
    })
}

/// The most commits a tooltip for marks too close to tell apart lists.
const STACK_LISTED: usize = 8;

/// What to pass to `.tooltip(..)` for commit marks drawn too close to point at one: each commit's
/// subject over when it was written, what it changed and where it went, newest first. `seen` keeps
/// the cards for the window's self-test.
pub fn commits_tip(
    commits: &[&Shipped],
    seen: Rc<RefCell<Option<Vec<CommitCard>>>>,
) -> impl Fn(&mut Window, &mut App) -> AnyView + 'static {
    let mut commits: Vec<Shipped> = commits.iter().map(|c| (*c).clone()).collect();
    commits.sort_by_key(|c| std::cmp::Reverse(c.at));
    fact_tip(move || {
        *seen.borrow_mut() = Some(commits.iter().map(Shipped::card).collect());
        let mut facts = Facts { heading: Some(format!("{} commits", commits.len())), ..Facts::default() };
        facts.rows.extend(commits.iter().take(STACK_LISTED).map(|c| {
            let mut lines = commit_lines(c);
            let shipped = c.card().shipped;
            if !shipped.is_empty() {
                lines.push(vec![FactText::Quiet(shipped.join(" · "))]);
            }
            Fact::Item(c.subject.clone(), lines)
        }));
        let more = commits.len().saturating_sub(STACK_LISTED);
        if more > 0 {
            facts.rows.push(Fact::Line(vec![FactText::Quiet(format!("and {more} more"))]));
        }
        facts
    })
}

/// One pill made of sections. Facts that belong together share one outline
/// and are told apart by a thin rule and their own tint, so a row carries one
/// shape and not a string of loose chips.
pub fn joined() -> Div {
    div()
        .h(px(theme::HEIGHT_INLINE))
        .min_w_0()
        .flex()
        .items_center()
        .rounded(px(theme::RADIUS_6))
        .border_1()
        .border_color(theme::border_control())
        .overflow_hidden()
        .type_sm()
}

/// A section of a `joined` pill. Every section after the first draws the rule
/// on its left.
pub fn section(id: impl Into<ElementId>, first: bool, tint: Option<Hsla>) -> Stateful<Div> {
    div()
        .id(id)
        .h_full()
        .px(px(theme::SPACE_6))
        .flex()
        .items_center()
        .gap(px(theme::SPACE_4))
        .when(!first, |d| d.border_l_1().border_color(theme::border_control()))
        .when_some(tint, |d, c| d.bg(theme::tint_chip(c)))
}

/// A matte surface with a quiet ring, as the brand guide builds one.
pub fn panel() -> Div {
    // Never shrinks: a page scrolls when its panels do not fit.
    div().flex_shrink_0().bg(theme::surface()).border_1().border_color(theme::ring()).rounded(px(theme::RADIUS_12))
}

/// How many things wait for the person, in the waits-for-you yellow: "2 waiting".
pub fn waiting_count(n: usize) -> Div {
    div().flex_none().type_sm().font_features(tnum()).text_color(theme::attention()).font_weight(FontWeight::SEMIBOLD).child(format!("{n} waiting"))
}

/// A section's heading inside a page or a panel: 12 semibold muted, with its count beside it.
pub fn section_label(title: impl Into<SharedString>, count: Option<String>) -> Div {
    div()
        .flex()
        .items_center()
        .gap(px(theme::SPACE_8))
        .type_sm()
        .font_weight(FontWeight::SEMIBOLD)
        .text_color(theme::muted())
        .child(div().min_w_0().clipped(title))
        .when_some(count, |d, n| d.child(count_num(n)))
}

pub fn panel_head(title: &str, right: impl IntoElement) -> Div {
    div()
        .h(px(theme::PANEL_HEAD))
        .flex_none()
        .px(px(theme::SPACE_16))
        .flex()
        .items_center()
        .justify_between()
        .gap(px(theme::SPACE_12))
        .child(div().type_lg().font_weight(FontWeight::SEMIBOLD).text_color(theme::text()).child(title.to_string()))
        .child(right)
}

/// How tall a chip or tag is: Small on a task's card, where rows are dense; Regular elsewhere.
#[derive(Clone, Copy, PartialEq, Debug)]
pub enum PillSize {
    Small,
    Regular,
}

/// The frame every chip, tag and count shares; the caller adds the fill and the text.
fn pill(size: PillSize) -> Div {
    let (height, radius) = match size {
        PillSize::Small => (18., theme::RADIUS_4),
        PillSize::Regular => (theme::HEIGHT_INLINE, theme::RADIUS_6),
    };
    div()
        .h(px(height))
        .px(px(theme::SPACE_6))
        .flex()
        .flex_none()
        .items_center()
        .rounded(px(radius))
        .type_xs()
        // A count in a chip keeps its width as it changes.
        .font_features(tnum())
        .whitespace_nowrap()
}

pub fn chip(text: impl Into<SharedString>, color: Hsla) -> Div {
    chip_sized(PillSize::Regular, color).child(text.into())
}

/// A chip's frame in `color` at `size`, for content the caller adds (an icon, a clipped name).
pub fn chip_sized(size: PillSize, color: Hsla) -> Div {
    pill(size).bg(theme::tint_chip(color)).text_color(color).font_weight(FontWeight::SEMIBOLD)
}

pub fn tag(text: impl Into<SharedString>) -> Div {
    tag_sized(PillSize::Regular).child(text.into())
}

/// A tag's frame at `size`, for content the caller adds (a clipped name with a tooltip).
pub fn tag_sized(size: PillSize) -> Div {
    pill(size).bg(theme::fill_control()).text_color(theme::body()).font_weight(FontWeight::MEDIUM)
}

/// A tag a person can take off: its text, then the one ×, `remove`, from `remove_x`.
pub fn tag_removable(text: impl Into<SharedString>, remove: Stateful<Div>) -> Div {
    tag_sized(PillSize::Regular).pr(px(theme::SPACE_2)).gap(px(theme::SPACE_2)).child(text.into()).child(remove)
}

/// A count inside a button or beside a heading: 16 high and round. `on_fill` is for one that sits
/// on a filled button, where the plain wash would not show.
pub fn count_badge(n: usize, on_fill: bool) -> Div {
    div()
        .h(px(16.))
        .min_w(px(16.))
        .px(px(theme::SPACE_4))
        .flex()
        .flex_none()
        .items_center()
        .justify_center()
        .rounded_full()
        .bg(if on_fill { alpha(theme::bg(), 0.22) } else { theme::wash_pressed() })
        .type_xs()
        .font_features(tnum())
        .child(n.to_string())
}

/// A status is always a color and a word together.
pub fn status(text: impl Into<SharedString>, color: Hsla) -> Div {
    div()
        .flex()
        .flex_none()
        .items_center()
        .gap(px(theme::SPACE_6))
        .type_sm()
        .font_features(tnum())
        .font_weight(FontWeight::SEMIBOLD)
        .text_color(color)
        .whitespace_nowrap()
        .child(div().size(px(6.)).rounded_full().bg(color))
        .child(text.into())
}

/// The color and the word for how much of a limit is used. The steps sit
/// where the rounded figure changes, so "80%" is never shown in two colors.
pub fn limit_look(used: Option<f32>) -> (Hsla, &'static str) {
    match used {
        Some(u) if u >= 99.5 => (theme::danger(), "Used up"),
        Some(u) if u >= 79.5 => (theme::warning(), "Nearly used up"),
        Some(_) => (theme::body(), ""),
        None => (theme::muted(), ""),
    }
}

pub fn meter(frac: f32, color: Hsla) -> Div {
    div()
        .h(px(4.))
        .rounded(px(theme::RADIUS_2))
        .bg(theme::wash_control_hover())
        .overflow_hidden()
        .child(div().h_full().rounded(px(theme::RADIUS_2)).bg(color).w(relative(frac.clamp(0.0, 1.0))))
}

/// `meter` whose fill moves to a new value and does not jump. `key` names what it measures.
pub fn meter_moving(key: impl Hash, frac: f32, color: Hsla) -> Div {
    meter(eased(("meter", key), frac.clamp(0.0, 1.0), MOVE), color).child(opening_frames().absolute())
}

pub fn mono(text: impl Into<SharedString>) -> Div {
    div().font_family(MONO).type_sm().font_weight(FontWeight::NORMAL).child(text.into())
}

/// Text whose digits keep one width.
pub fn num(text: impl Into<SharedString>) -> Div {
    div().font_features(tnum()).whitespace_nowrap().child(text.into())
}

/// How long ago `at` was ("5m ago"), in tabular figures, with the exact time on hover. Every
/// relative time in the app is drawn with this.
pub fn ago(id: impl Into<ElementId>, at: std::time::SystemTime) -> Stateful<Div> {
    num(fmt_ago(at)).id(id).tipped(weekday_time(at))
}

/// `ago` after a word or two that say what happened: "updated 5m ago".
pub fn ago_after(id: impl Into<ElementId>, lead: &str, at: std::time::SystemTime) -> Stateful<Div> {
    num(format!("{lead} {}", fmt_ago(at))).id(id).tipped(weekday_time(at))
}

/// A count shortened past 9,999 ("25.8k"), with the full count on hover when it is shortened.
pub fn big_num(id: impl Into<ElementId>, prefix: &str, n: u64) -> Stateful<Div> {
    let short = fmt_big(n);
    let full = fmt_count(n);
    num(format!("{prefix}{short}")).id(id).when(short != n.to_string(), |d| d.tipped(format!("{prefix}{full}")))
}

/// The count beside a title, a tab or a section: tabular figures, medium, muted.
pub fn count_num(text: impl Into<SharedString>) -> Div {
    num(text).flex_none().font_weight(FontWeight::MEDIUM).text_color(theme::muted())
}

/// A key as a small cap, for the place that says what the key does.
pub fn keycap(glyph: impl Into<SharedString>, tone: Hsla) -> Div {
    div()
        .h(px(16.))
        .min_w(px(16.))
        .px(px(theme::SPACE_4))
        .flex()
        .flex_none()
        .items_center()
        .justify_center()
        .rounded(px(theme::RADIUS_4))
        .border_1()
        .border_color(theme::tint_border(tone))
        .font_family(SANS)
        .type_mark()
        .font_weight(FontWeight::MEDIUM)
        .text_color(tone)
        .child(glyph.into())
}

pub fn dot_sep() -> Div {
    div().flex_none().text_color(theme::placeholder()).child("·")
}

/// The big figure on a tile.
pub fn figure(text: impl Into<SharedString>) -> Div {
    div()
        .font_family(DISPLAY)
        .font_features(theme::features_figure())
        .type_figure()
        .font_weight(FontWeight::SEMIBOLD)
        .text_color(theme::text())
        .whitespace_nowrap()
        .child(text.into())
}

/// How many marks fit a stat tile's picture, and which of `n` of them to draw: past that the
/// first few and a "+N" in the last place.
pub const TILE_MARKS: usize = 4;

pub fn tile_marks(n: usize) -> (usize, usize) {
    if n <= TILE_MARKS { (n, 0) } else { (TILE_MARKS - 1, n - (TILE_MARKS - 1)) }
}

/// The last mark of a stat tile's picture when more than fit: how many are not drawn.
pub fn more_mark(n: usize) -> Div {
    div()
        .size(px(26.))
        .flex()
        .flex_none()
        .items_center()
        .justify_center()
        .rounded(px(theme::RADIUS_6))
        .bg(theme::fill_control())
        .type_xs()
        .font_features(tnum())
        .font_weight(FontWeight::MEDIUM)
        .text_color(theme::muted())
        .child(format!("+{n}"))
}

/// A figure with its label above, its trend beside it and one line of context below.
pub fn stat_tile(glyph: impl Into<Option<Drawn>>, label: &str, value: String, caption: String, chart: impl IntoElement) -> Div {
    stat_tile_of(glyph, label, figure(value), caption, chart)
}

/// The same tile around a figure the caller draws, such as one still loading.
pub fn stat_tile_of(glyph: impl Into<Option<Drawn>>, label: &str, value: Div, caption: String, chart: impl IntoElement) -> Div {
    stat_tile_marked(glyph, label, None, value, caption, chart)
}

/// The same tile with a mark at the end of its label row, such as what waits for the person.
pub fn stat_tile_marked(glyph: impl Into<Option<Drawn>>, label: &str, mark: Option<Div>, value: Div, caption: String, chart: impl IntoElement) -> Div {
    panel()
        .flex_1()
        .min_w_0()
        .p(px(theme::SPACE_16))
        .flex()
        .flex_col()
        .child(
            div()
                .flex()
                .items_center()
                .gap(px(theme::SPACE_6))
                .children(glyph.into().map(|g| icon(g, theme::ICON_SM, theme::muted())))
                .child(div().min_w_0().type_base().font_weight(FontWeight::MEDIUM).text_color(theme::muted()).clipped(label.to_string()))
                .children(mark.map(|m| div().flex_1().flex().justify_end().child(m))),
        )
        .child(
            div()
                .mt(px(theme::SPACE_6))
                .flex()
                .items_end()
                .gap(px(theme::SPACE_12))
                .child(value.flex_none())
                .child(div().flex_1().min_w_0().flex().justify_end().child(div().w_full().max_w(px(124.)).h(px(36.)).child(chart))),
        )
        // One line, so the tiles of a row keep one height; a cut caption shows in full on hover.
        .when(!caption.is_empty(), |d| d.child(div().mt(px(theme::SPACE_6)).min_w_0().type_base().text_color(theme::muted()).clipped(caption)))
}

/// Stands where a figure will be while it is read: characters that keep changing.
pub fn scramble(chars: usize, seed: usize) -> Div {
    const GLYPHS: &[u8] = b"abcdef0123456789#%&*+=<>/\\";
    let tick = if charts::still() {
        0
    } else {
        // Drawn from the clock: it asks the frame loop for its next frame, as a moving mark does.
        charts::mark_moved();
        (now() * 14.0) as u64
    };
    let text: String = (0..chars)
        .map(|i| {
            // Each place changes at its own pace, so the line shimmers and does not blink.
            let mut h = DefaultHasher::new();
            (seed, i, (tick + i as u64 * 7) / (2 + (i as u64 * 5 + seed as u64) % 4)).hash(&mut h);
            GLYPHS[(h.finish() % GLYPHS.len() as u64) as usize] as char
        })
        .collect();
    div().flex().flex_none().font_family(MONO).text_color(theme::placeholder()).whitespace_nowrap().child(text)
}

impl Shell {
    pub fn loading_state(&self, label: &'static str) -> Div {
        div()
            .flex_1()
            .min_h_0()
            .flex()
            .flex_col()
            .items_center()
            .justify_center()
            .gap(px(theme::SPACE_12))
            .type_md()
            .text_color(theme::muted())
            .child(charts::working(Glyph::Loading, 28., theme::working())) // scale: a page-sized loading picture, larger than any icon
            .child(label)
    }
}

/// An empty state in the middle of a page.
pub fn page_state(state: Div) -> Div {
    div().flex_1().min_h_0().flex().flex_col().items_center().justify_center().pb(px(60.)).child(state)
}

pub fn empty(title: &str, hint: &str) -> Div {
    empty_with(None, title, hint)
}

/// What a page or a list shows when it has nothing: a picture of what would be there, what is
/// true now, and what fills it. A caller adds the button that fills it as a child.
pub fn empty_state(picture: impl Into<Drawn>, title: &str, hint: &str) -> Div {
    empty_with(Some(picture.into()), title, hint)
}

fn empty_with(picture: Option<Drawn>, title: &str, hint: &str) -> Div {
    div()
        .relative()
        .w_full()
        .py(px(theme::SPACE_32))
        .px(px(theme::SPACE_16))
        .flex()
        .flex_col()
        .items_center()
        .gap(px(theme::SPACE_4))
        .text_align(gpui::TextAlign::Center)
        .children(crate::controls::rowless_mark())
        .when_some(picture, |d, picture| {
            d.child(
                div()
                    .size(px(38.))
                    .mb(px(theme::SPACE_8))
                    .flex()
                    .flex_none()
                    .items_center()
                    .justify_center()
                    .rounded(px(theme::RADIUS_10))
                    .bg(theme::fill_control())
                    .border_1()
                    .border_color(theme::ring())
                    .child(icon(picture, theme::ICON_LG, theme::muted())),
            )
        })
        .child(crate::controls::probe(
            div().type_lg().text_color(theme::text()).font_weight(FontWeight::MEDIUM).child(title.to_string()),
            || format!("empty {title}"),
        ))
        .when(!hint.is_empty(), |d| {
            d.child(crate::controls::probe(
                div().max_w(px(420.)).text_color(theme::muted()).type_base().child(hint.to_string()),
                || format!("empty hint {title}"),
            ))
        })
}

/// Five small squares, split between added and removed lines the way the counts are.
pub fn diff_squares(added: u64, removed: u64) -> Div {
    // Capped well under u32::MAX, so the sum in `diff_blocks` cannot overflow.
    let cap = |n: u64| n.min(1 << 30) as u32;
    let (green, red) = diff_blocks(cap(added), cap(removed));
    div().flex().flex_none().items_center().gap(px(theme::SPACE_2)).children((0..5).map(move |i| {
        div().size(px(7.)).rounded(px(theme::RADIUS_2)).bg(if i < green {
            theme::success()
        } else if i < green + red {
            theme::danger()
        } else {
            theme::wash_pressed()
        })
    }))
}

/// How far below its place a menu starts as it opens: it rises into place as it fades in.
fn menu_rise(id: &'static str) -> f32 {
    theme::SPACE_4 * (1. - opening(id, OPEN_QUICK))
}

thread_local! {
    /// Set while a row of pickers near the window's top is built: its menus open below it.
    static MENUS_BELOW: std::cell::Cell<bool> = const { std::cell::Cell::new(false) };
}

/// Builds pickers whose menus open below them, for a row near the top of the window, where a
/// menu that opened above would leave it.
pub fn with_menus_below<T>(build: impl FnOnce() -> T) -> T {
    MENUS_BELOW.set(true);
    let built = build();
    MENUS_BELOW.set(false);
    built
}

/// A menu that opens above the control it belongs to and closes on a click anywhere else.
pub(crate) fn menu(id: &'static str, width: f32, cx: &mut Context<Shell>) -> gpui::Stateful<Div> {
    if MENUS_BELOW.get() {
        return menu_card(id, width, cx).top(relative(1.)).left_0().below_gap(6.);
    }
    menu_card(id, width, cx).bottom(relative(1.)).left_0().above_gap(6. - menu_rise(id))
}

/// A menu that opens above the control it belongs to and grows to the left from the control's
/// right edge: for a control near the window's right edge, such as one in a side panel's footer.
pub(crate) fn menu_left(id: &'static str, width: f32, cx: &mut Context<Shell>) -> gpui::Stateful<Div> {
    if MENUS_BELOW.get() {
        return menu_card(id, width, cx).top(relative(1.)).right_0().below_gap(6.);
    }
    menu_card(id, width, cx).bottom(relative(1.)).right_0().above_gap(6. - menu_rise(id))
}

/// How far a menu keeps from every edge of the window.
const MENU_EDGE: f32 = theme::SPACE_8;

thread_local! {
    /// How far left each open menu was moved to stay inside the window, by its id.
    static MENU_SHIFT: std::cell::RefCell<std::collections::HashMap<&'static str, f32>> = Default::default();
    /// How far up each open menu was moved to stay above the window's bottom edge, by its id.
    static MENU_LIFT: std::cell::RefCell<std::collections::HashMap<&'static str, f32>> = Default::default();
    /// Where each open menu's rows are scrolled, by id, and the frame they were last drawn in.
    static MENU_SCROLL: std::cell::RefCell<std::collections::HashMap<&'static str, (Scroll, u64)>> = Default::default();
}

/// The scroll place of a menu's rows. A menu opened again starts at its first row.
fn menu_scroll(key: &'static str) -> Scroll {
    let frame = crate::controls::frame();
    MENU_SCROLL.with_borrow_mut(|m| {
        let (scroll, last) = m.entry(key).or_default();
        if *last + 1 < frame {
            *scroll = Scroll::default();
        }
        *last = frame;
        scroll.clone()
    })
}

/// Gives menu rows that scroll the shared scrollbar, with a strip on the right kept clear for it
/// while there are more rows than fit, so a press on the bar never lands on a row. A menu that
/// fits looks as it did. Whether the rows overflow is read from the frame before; when that
/// changes, one more frame is drawn.
fn menu_scrolled(area: gpui::Stateful<Div>, key: &'static str) -> gpui::Stateful<Div> {
    menu_scrolled_with(area, &menu_scroll(key))
}

/// `menu_scrolled` for rows whose owner keeps their scroll place, such as the switcher's, which
/// scrolls the row Up or Down reached into view.
pub fn menu_scrolled_with(area: gpui::Stateful<Div>, scroll: &Scroll) -> gpui::Stateful<Div> {
    let (long, check) = menu_overflow(&scroll.handle);
    area.overflow_y_scroll().when(long, |d| d.pr(px(MENU_BAR_STRIP))).child(check).scrolled(scroll)
}

/// How wide a strip on the right menu rows keep clear for the shared scrollbar while they overflow.
pub const MENU_BAR_STRIP: f32 = theme::SPACE_12;

/// Whether the rows `handle` scrolls run past their area, as the frame before measured them, and
/// a child for that area that draws one more frame when that changes. While they do, the rows
/// keep `MENU_BAR_STRIP` clear, so a press on the bar never lands on a row. A list that is not a
/// `Div`, such as a `uniform_list`, uses this with its base handle.
pub fn menu_overflow(handle: &gpui::ScrollHandle) -> (bool, gpui::Canvas<()>) {
    let long = handle.max_offset().y > px(0.);
    let handle = handle.clone();
    let check = move |_: gpui::Bounds<gpui::Pixels>, window: &mut Window, _: &mut gpui::App| {
        if (handle.max_offset().y > px(0.)) != long {
            window.on_next_frame(|window, _| window.refresh());
        }
    };
    (long, gpui::canvas(check, |_, _, _, _| {}).absolute().size_0())
}

/// How far a menu's rows are scrolled down, for the self-test.
pub fn menu_scrolled_by(key: &'static str) -> f32 {
    MENU_SCROLL.with_borrow(|m| m.get(key).map_or(0., |(s, _)| -f32::from(s.handle.offset().y)))
}

/// The rows of a menu under a head that stays in view, such as its filter field: they scroll
/// on their own, with the shared scrollbar. `key` names the list.
pub fn menu_rows(key: &'static str) -> gpui::Stateful<Div> {
    menu_scrolled(div().id(key).min_h_0().flex().flex_col(), key)
}

/// How far up a menu drawn from `top` to `bottom` with `lift` already applied must move so it
/// stays `MENU_EDGE` above the bottom of a window `height` tall, and never so far that it leaves
/// the top edge. It never moves down: a menu that opens upward keeps its place.
fn menu_lift(top: f32, bottom: f32, lift: f32, height: f32) -> f32 {
    menu_shift(top, bottom, lift, height).max(0.)
}

/// The gap between a menu's card and its control, kept together with how far the card was moved
/// up to stay inside the window's bottom edge. An owner sets these in place of `mt` and `mb`, which
/// would undo the move: the card would then be measured as moved and moved again on every frame.
pub trait MenuGap {
    /// The gap above a menu that opens below its control.
    fn below_gap(self, gap: f32) -> Self;
    /// The gap under a menu that opens above its control.
    fn above_gap(self, gap: f32) -> Self;
}

impl MenuGap for gpui::Stateful<Div> {
    fn below_gap(mut self, gap: f32) -> Self {
        let lift = lift_of(&mut self);
        self.mt(px(gap - lift))
    }

    fn above_gap(mut self, gap: f32) -> Self {
        let lift = lift_of(&mut self);
        self.mb(px(gap + lift))
    }
}

fn lift_of(card: &mut gpui::Stateful<Div>) -> f32 {
    match &card.interactivity().element_id {
        Some(gpui::ElementId::Name(id)) => MENU_LIFT.with_borrow(|m| m.get(id.as_ref()).copied()).unwrap_or(0.),
        _ => 0.,
    }
}

/// How far left a menu drawn from `left` to `right` with `shift` already applied must move so it
/// stays `MENU_EDGE` inside a window `width` wide: past the right edge it moves left, and never so
/// far that it leaves the left edge.
fn menu_shift(left: f32, right: f32, shift: f32, width: f32) -> f32 {
    let (left, right) = (left + shift, right + shift);
    let over = (right - (width - MENU_EDGE)).max(0.);
    over.min((left - MENU_EDGE).max(0.)) - (MENU_EDGE - left).max(0.)
}

/// A menu's card, for its owner to place. Wherever it is placed, it moves left and up to stay
/// inside the window, as measured on the frame before, so a menu near the right or the bottom
/// edge is never cut. An owner that sets the gap above the card uses `below_gap`, not `mt`.
pub fn menu_card(id: &'static str, width: f32, cx: &mut Context<Shell>) -> gpui::Stateful<Div> {
    let shift = MENU_SHIFT.with_borrow(|m| m.get(id).copied().unwrap_or(0.));
    let lift = MENU_LIFT.with_borrow(|m| m.get(id).copied().unwrap_or(0.));
    // The card's place, as its scroll handle took it this frame. A measuring child stretched over
    // the card would count as content and make every menu scroll by its padding.
    let card = menu_scroll(id).handle;
    let fit = move |_: gpui::Bounds<gpui::Pixels>, window: &mut Window, _: &mut gpui::App| {
        let bounds = card.bounds();
        let room = window.viewport_size();
        let next = menu_shift(f32::from(bounds.left()), f32::from(bounds.right()), shift, f32::from(room.width));
        let up = menu_lift(f32::from(bounds.top()), f32::from(bounds.bottom()), lift, f32::from(room.height));
        if (next - shift).abs() > 0.5 || (up - lift).abs() > 0.5 {
            MENU_SHIFT.with_borrow_mut(|m| m.insert(id, next));
            MENU_LIFT.with_borrow_mut(|m| m.insert(id, up));
            // A refresh while drawing is dropped: draw the moved card on the next frame.
            window.on_next_frame(|window, _| window.refresh());
        }
    };
    float_card()
        .id(id)
        .when_some(trap_focus(Trap::Menu), |d, focus| d.track_focus(&focus))
        .absolute()
        // A margin moves an absolute card whether its owner pins its left or its right edge.
        .ml(px(-shift))
        .mr(px(shift))
        .mt(px(-lift))
        .mb(px(lift))
        .w(px(width))
        .max_h(px(340.))
        .p(px(theme::SPACE_4))
        .flex()
        .flex_col()
        // A menu with a head that stays in view scrolls its `menu_rows`; this card then fits.
        .map(|d| menu_scrolled(d, id))
        .child(gpui::canvas(fit, |_, _, _, _| {}).absolute().size_0())
        // It fades in as it opens; `menu` and `menu_left` also lift it into place.
        .opacity(opening(id, OPEN_QUICK)) // opacity: a menu fades in as it opens
        .child(opening_frames().absolute())
        .occlude()
        .on_mouse_down_out(cx.listener(|this, _, _, cx| this.shut_run_menu(cx)))
        // Up and Down in the menu's filter field move to its rows, as they do from a row. Any other
        // field in a menu, such as a review's note, keeps them for its caret.
        .capture_action(cx.listener(|this, _: &crate::input::Up, window, cx| {
            if this.menu_filter.read(cx).focus_handle(cx).is_focused(window) {
                cx.stop_propagation();
                this.tab(false, window, cx)
            }
        }))
        .capture_action(cx.listener(|this, _: &crate::input::Down, window, cx| {
            if this.menu_filter.read(cx).focus_handle(cx).is_focused(window) {
                cx.stop_propagation();
                this.tab(true, window, cx)
            }
        }))
}

pub(crate) fn menu_head(text: impl Into<SharedString>) -> Div {
    div()
        .h(px(26.))
        .px(px(theme::SPACE_8))
        .flex()
        .flex_none()
        .items_center()
        .type_xs()
        .font_weight(FontWeight::MEDIUM)
        .text_color(theme::muted())
        .child(text.into())
}

/// A control that opens a menu: quiet until hovered, lit while its menu is open.
pub(crate) fn picker(id: impl Into<gpui::ElementId>, open: bool) -> gpui::Stateful<Div> {
    // A toolbar of several pickers: the tighter side padding keeps them on one line.
    ButtonSize::REGULAR.ghost_frame(id, open).justify_start().px(px(theme::SPACE_8))
}

/// The closed model picker names the model only: the menu says which one is the default.
fn model_label(models: &ModelList, choice: Option<&str>) -> Div {
    div().min_w_0().clipped(models.shown(choice))
}

pub(crate) fn model_row(
    id: impl Into<gpui::ElementId>,
    icon: Option<gpui::AnyElement>,
    provider: &str,
    models: &ModelList,
    model: Option<&str>,
    selected: bool,
) -> gpui::Stateful<Div> {
    let default = (model.is_none() && models.configured.is_some()).then(|| "· default".into());
    menu_row(id, icon, models.label(model).to_owned(), default, selected).when(model.is_none(), |d| d.tipped(models.hint(provider)))
}

/// The row over a message box, the same in a task's panel and the Super Agent drawer: who
/// answers (the box's own words say what the pickers are for, so they carry no label), how full its context is, and, while it idles, the button that stops it. The caller
/// adds what only its place has after it, and the scroll steps float over the conversation.
pub fn agent_row(
    shell: &Shell,
    w: &World,
    at: u8,
    dir: String,
    meter: Option<Div>,
    thread: Option<&std::sync::Arc<crate::acp::Thread>>,
    cx: &mut Context<Shell>,
) -> Div {
    div()
        .flex()
        .items_center()
        .gap(px(theme::SPACE_8))
        .min_w_0()
        .child(run_pickers(shell, w, at, dir, cx))
        .children(meter)
        .children(agent_stop(if at == 0 { "agent-end" } else { "agent-rest" }, thread.cloned(), cx))
        .children(thread.and_then(plan_mark))
}

/// Stops an agent at rest. While the agent answers it is off and says why, so it does not come and
/// go with each message. With no agent running there is nothing to stop, and it is not shown.
pub fn agent_stop(id: &'static str, thread: Option<std::sync::Arc<crate::acp::Thread>>, cx: &mut Context<Shell>) -> Option<gpui::Stateful<Div>> {
    use crate::acp::State;
    let state = thread.as_ref()?.state();
    let rests = matches!(state, State::Preparing | State::Waiting);
    if !rests && !matches!(state, State::Working) {
        return None;
    }
    let stop = IconSize::SMALL
        .button_if(id, Glyph::Stop, "Stops this agent. Your next message starts it again.", rests, "The agent is answering. Stop it in the message box.")
        .when_some(thread.filter(|_| rests), |d, thread| {
            d.on_click(cx.listener(move |this, _, _, cx| {
                thread.close();
                this.say("Agent stopped", cx);
            }))
        });
    Some(stop)
}

/// Says that the agent is in plan mode, beside its pickers. Nothing in its usual mode.
pub fn plan_mark(thread: &std::sync::Arc<crate::acp::Thread>) -> Option<gpui::Stateful<Div>> {
    thread.plans().then(|| {
        div()
            .id("plan-mode")
            .flex_none()
            .type_sm()
            .text_color(theme::cyan())
            .tipped("The agent plans and changes nothing. Send /plan to leave.")
            .child("Plan mode")
    })
}

/// What a row of agent pickers is for, in front of it: without it the row reads as loose settings.
pub(crate) fn pickers_label(text: &'static str, says: &'static str) -> gpui::Stateful<Div> {
    div().id(text).flex_none().type_sm().text_color(theme::muted()).tipped(says).child(text)
}

fn speed_picker(codex: bool, chosen: Speed, offered: Option<Speeds>, cx: &mut Context<Shell>) -> Div {
    let choices = [Speed::Standard, Speed::Fast, Speed::Ultrafast];
    let row = segmented_small(choices.into_iter().take(if codex { 3 } else { 2 }).enumerate().map(|(i, speed)| {
        let able = !offered.is_some_and(|s| !s.supports(speed));
        segment_if(("agent-speed", i), speed.name(), chosen == speed, able, "Unavailable for this model and account")
            .when(able, |d| {
                d.tipped(match speed {
                    Speed::Standard => "Standard speed and usage",
                    Speed::Fast => "Faster responses with higher usage",
                    Speed::Ultrafast => "Fastest responses with the highest usage. Requires an eligible model and account.",
                })
                .on_click(cx.listener(move |this, _, _, cx| this.pick_run("speed", Some(speed.name().into()), cx)))
            })
            .flex_1()
            .justify_center()
    }));
    div().flex_none().px(px(theme::SPACE_4)).pb(px(theme::SPACE_4)).child(row)
}

/// What a press on a model does with it. None is the agent's own choice.
pub(crate) type PickModel = std::rc::Rc<dyn Fn(&mut Shell, Option<String>, &mut Context<Shell>)>;

/// A press on a row or on a version's button in it, which picks another model than its row does.
fn model_press(row: gpui::Stateful<Div>, pick: &PickModel, model: Option<String>, cx: &mut Context<Shell>) -> gpui::Stateful<Div> {
    let pick = pick.clone();
    row.on_click(cx.listener(move |this, _, _, cx| {
        cx.stop_propagation();
        pick(this, model.clone(), cx)
    }))
}

/// The menu of an agent's models, with one button for each version of a family. A server's long
/// list has a search field instead.
pub(crate) fn model_menu(
    target: &str,
    models: &ModelList,
    server: Option<&crate::model::ModelServer>,
    now: Option<&str>,
    search: &gpui::Entity<crate::input::TextInput>,
    pick: PickModel,
    cx: &mut Context<Shell>,
) -> gpui::Stateful<Div> {
    if let Some(server) = server {
        let query = search.read(cx).text().trim().to_lowercase();
        let long = server.models.len() > MODEL_SEARCH_FROM;
        let found: Vec<&(String, String)> =
            server.models.iter().filter(|(alias, id)| !long || query.split_whitespace().all(|q| alias.to_lowercase().contains(q) || id.to_lowercase().contains(q))).collect();
        let none = found.is_empty();
        return menu("menu-model", 340., cx)
            .max_h(px(420.))
            .child(menu_head("Model"))
            .when(long, |d| d.child(div().px(px(theme::SPACE_8)).pb(px(theme::SPACE_6)).child(crate::controls::text_field(search).type_base())))
            .child(menu_rows("server-model-rows").children(found.into_iter().take(MODEL_ROWS_MOST).enumerate().map(|(i, (alias, id))| {
                menu_row(("server-model", i), None, alias.clone(), None, now == Some(alias.as_str()))
                    .tipped(id.clone())
                    .map(|d| model_press(d, &pick, Some(alias.clone()), cx))
            })))
            .when(none, |d| d.child(div().px(px(theme::SPACE_12)).py(px(theme::SPACE_8)).type_base().text_color(theme::muted()).child("No model matches")));
    }
    menu("menu-model", theme::MENU_PICKER, cx)
        .child(menu_head("Model"))
        .children(models.rows().into_iter().enumerate().map(|(i, row)| {
            let m = match row {
                ModelRow::Plain(m) => m,
                // A family: its name, then one button per version. The row itself picks the first listed.
                ModelRow::Family(family, ids) => {
                    let on = now.map(str::to_owned).or_else(|| models.configured.clone()).or_else(|| models.first_explicit());
                    let first = ids.first().map(|id| id.to_string());
                    let parts = ids
                        .iter()
                        .enumerate()
                        .map(|(n, id)| {
                            let number = family_of(id).map(|(_, number)| number.to_string()).unwrap_or_else(|| id.to_string());
                            let to = Some(id.to_string());
                            segment(("model-family", i * 16 + n), number, on.as_deref() == Some(*id)).tipped(id.to_string()).map(|d| model_press(d, &pick, to.clone(), cx))
                        })
                        .collect::<Vec<_>>();
                    return menu_row(("model", i), None, family.to_string(), None, false)
                        .child(segmented_small(parts))
                        .map(|d| model_press(d, &pick, first.clone(), cx));
                }
            };
            // An alias with several versions offers them in its row: the alias
            // follows the newest, and a version stays on that one.
            let versions = m.map(|alias| models.versions(alias)).filter(|v| v.len() > 1).unwrap_or(&[]);
            let pinned = now.filter(|id| versions.iter().any(|v| v == id));
            let selected = models.selected(now, m) || pinned.is_some();
            let value = m.map(str::to_owned);
            let row = model_row(("model", i), None, target, models, m, selected && versions.is_empty());
            let row = if versions.is_empty() {
                row
            } else {
                let latest = value.clone();
                let parts = std::iter::once(
                    segment(("model-latest", i), "Latest", selected && pinned.is_none())
                        .tipped("Follows the newest model of this family.")
                        .map(|d| model_press(d, &pick, latest.clone(), cx)),
                )
                .chain(versions.iter().enumerate().map(|(n, id)| {
                    let number = models.version_of(id).map(|(_, number)| number).unwrap_or_else(|| id.clone());
                    let to = Some(id.clone());
                    segment(("model-version", i * 16 + n), number, pinned == Some(id.as_str()))
                        .tipped(format!("Stays on {id}."))
                        .map(|d| model_press(d, &pick, to.clone(), cx))
                }))
                .collect::<Vec<_>>();
                row.child(segmented_small(parts))
            };
            row.map(|d| model_press(d, &pick, value.clone(), cx))
        }))
}

/// What a run starts with, as three quiet controls: the agent or preset, its model, and a menu
/// for the account, speed and effort. Each opens a menu above it.
/// `at` says which row this is, so a menu opens in the row that was pressed: 0 a task's,
/// 1 the drawer's, 2 a fork's, 3 a selection's, 4 an automatic review's.
/// A server's model menu gets a search field once it lists more than this many.
const MODEL_SEARCH_FROM: usize = 10;
/// The most rows a model menu draws at once: the search narrows a longer list.
const MODEL_ROWS_MOST: usize = 200;

fn preset_facts(name: &str, preset: &RunPreset, missing: &[String]) -> Facts {
    let mut facts = Facts::titled(name);
    if !missing.is_empty() {
        facts = facts.line(vec![FactText::Text(format!("Sign in to {} to use this preset. Opens Accounts.", crate::setup::list(missing)))]);
    }
    facts = facts.pair("Lead", vec![FactText::Text("Runs the task".into()), FactText::Quiet(preset.lead.join(" → "))]);
    for r in preset.roles.iter().take(6) {
        let mode = match r.mode.as_str() {
            crate::presets::ADVISES => "Advises",
            crate::presets::EDITS => "Edits files",
            crate::presets::INSIDE => "Joins the lead",
            _ => "Helps",
        };
        let purpose = if r.when.is_empty() { mode.to_string() } else { format!("{mode} · {}", crate::model::short(&r.when.join(", "), 84)) };
        facts = facts.pair(&r.name, vec![FactText::Text(purpose), FactText::Quiet(r.targets.join(" → "))]);
    }
    if preset.roles.len() > 6 {
        facts = facts.line(vec![FactText::Quiet(format!("{} more helpers", preset.roles.len() - 6))]);
    }
    facts
}

pub fn run_pickers(shell: &Shell, w: &World, at: u8, dir: String, cx: &mut Context<Shell>) -> Div {
    let on = |menu: &'static str| shell.run_menu == Some(menu) && shell.picker_at.get() == at;
    // The agents a run can start with: the ones that have an account signed in here.
    let mut agents: Vec<String> =
        w.providers.iter().filter(|pr| pr.accounts.iter().any(|a| a.ok)).map(|pr| pr.name.to_lowercase()).collect();
    let signed_in = agents.clone();
    // Before the accounts are read the two common ones stand in. With none signed in the menu
    // offers no agent: it leads to the page where one is signed in.
    if agents.is_empty() && !w.signed_out() {
        agents = vec!["claude".into(), "codex".into()];
    }
    // This row's own picks: another row's are not shown here.
    let (target, (run_account, run_model, run_effort, run_speed)) = shell.pick_of(at, &dir);
    let preset = shell.is_preset(&dir, &target);
    let empty = ModelList::default();
    let base = shell.models.get(&target).unwrap_or(&empty);
    // An account bound to another server, such as OpenRouter, reads as a provider of its own:
    // its row in the agent menu, its own models, and no other account beside it.
    let server = base.server(run_account.as_deref()).filter(|_| !preset);
    // A session open on this target says which effort levels its model takes and which is in use,
    // so the menu never offers one the model refuses. Before any session: every level coop knows.
    // With no account picked, coop moves a session to another account when one reaches its limit.
    // The menu marks the account the session runs on, not the default it started on.
    let account_now = run_account.clone().or_else(|| {
        let spec = run_spec(&target, run_model.as_deref(), run_effort.as_deref(), None);
        let threads = shell.project_threads.values().chain(shell.threads.values()).chain(shell.fork_threads.values());
        threads.filter(|t| t.spec.dir == dir && t.current_spec().argv.last() == Some(&spec)).find_map(|t| t.account())
    });
    let (efforts, effort_now) = {
        let spec = run_spec(&target, run_model.as_deref(), run_effort.as_deref(), run_account.as_deref());
        let threads = shell.project_threads.values().chain(shell.threads.values()).chain(shell.fork_threads.values());
        let live = threads.filter(|t| t.spec.dir == dir && t.current_spec().argv.last() == Some(&spec)).find_map(|t| t.efforts());
        match live {
            Some((levels, now)) => (levels, now.or(run_effort.clone())),
            // A model on another server takes these three: a session asked for more runs at medium.
            None if server.is_some() => (["low", "medium", "high"].map(String::from).to_vec(), run_effort.clone()),
            None => (["low", "medium", "high", "xhigh", "max"].map(String::from).to_vec(), run_effort.clone()),
        }
    };
    let server_list = server.map(|s| s.list());
    let models = server_list.as_ref().unwrap_or(base);
    let accounts: Vec<&Account> = (w.providers.iter().filter(|pr| pr.name.to_lowercase() == target).flat_map(|pr| pr.accounts.iter()))
        .filter(|a| match server {
            Some(server) => a.name == server.account,
            None => base.server(Some(a.name.as_str())).is_none(),
        })
        .collect();
    // Every server account of a signed-in agent, as "<agent>@<account>" with its name in the menu.
    let servers: Vec<(String, String)> = (agents.iter().filter(|a| signed_in.contains(a)))
        .flat_map(|agent| shell.models.get(agent).into_iter().flat_map(move |m| m.servers.iter().map(move |s| (format!("{agent}@{}", s.account), s.label()))))
        .collect();
    let chevron = || icon(Glyph::OpensBelow, theme::ICON_SM, theme::muted());
    // Automatic review and the drawer both use the project's live ACP session.
    let speed = !preset && matches!(at, 1 | 4) && matches!(target.as_str(), "codex" | "claude");
    // The effort is always named, so only an account or a speed other than the usual one lights the icon.
    let changed = run_account.is_some() || (speed && run_speed != Speed::Standard);

    let agent = div()
        .relative()
        .flex_none()
        .child(
            picker("pick-agent", on("agent"))
                .child(if preset {
                    icon(Glyph::Preset, theme::ICON_SM, theme::text())
                } else if server.is_some() {
                    icon(Glyph::Network, theme::ICON_SM, theme::text())
                } else {
                    agent_icon(&target, RunKind::Run, theme::ICON_SM, theme::text())
                })
                .child(server.map_or_else(|| target.clone(), |s| s.label()))
                .child(chevron())
                .on_click({
                    let dir = dir.clone();
                    cx.listener(move |this, _, _, cx| this.toggle_picker(at, "agent", &dir, cx))
                }),
        )
        .when(on("agent"), |d| {
            d.child(
                gpui::deferred(
                    menu("menu-agent", theme::MENU_PICKER, cx)
                        .child(menu_head("Agent"))
                        .when(agents.is_empty(), |d| {
                            d.child(
                                menu_row(
                                    "agent-sign-in",
                                    Some(icon(Glyph::SignIn, theme::ICON_SM, theme::attention()).into_any_element()),
                                    "Sign in to an account".into(),
                                    None,
                                    false,
                                )
                                .on_click(cx.listener(|this, _, _, cx| {
                                        this.run_menu = None;
                                        this.go(Page::Accounts, cx);
                                    })),
                            )
                        })
                        .children(agents.iter().enumerate().map(|(i, a)| {
                            menu_row(
                                ("agent", i),
                                Some(agent_icon(a, RunKind::Run, theme::ICON_SM, theme::text()).into_any_element()),
                                a.clone(),
                                None,
                                *a == target && server.is_none(),
                            )
                            .on_click({
                                let value: Option<String> = Some(a.clone());
                                cx.listener(move |this, _, _, cx| this.pick_run("agent", value.clone(), cx))
                            })
                        }))
                        .children(servers.iter().enumerate().map(|(i, (value, label))| {
                            let (agent, account) = value.split_once('@').unwrap_or_default();
                            let on = server.is_some_and(|s| s.account == account) && target == agent;
                            menu_row(("agent-server", i), Some(icon(Glyph::Network, theme::ICON_SM, theme::text()).into_any_element()), label.clone(), None, on)
                                .tipped(format!("Runs {} on the account {account}, with that server’s models.", crate::setup::agent_name(agent)))
                                .on_click({
                                    let value = Some(value.clone());
                                    cx.listener(move |this, _, _, cx| this.pick_run("server", value.clone(), cx))
                                })
                        }))
                        .child(div().my(px(theme::SPACE_4)).h(px(1.)).flex_none().bg(theme::rule()))
                        .child(menu_head("Presets").child(div().flex_1()).child(
                            IconSize::SMALL.button("manage-presets", Glyph::Options, "Manage presets")
                                .on_click(cx.listener(|this, _, window, cx| this.manage_presets(false, window, cx))),
                        ))
                        .when_some(shell.presets_for(&dir), |d, presets| {
                            d.when(presets.is_empty(), |d| {
                                d.child(menu_row("add-preset", Some(icon(Glyph::Add, theme::ICON_SM, theme::text()).into_any_element()), "Add preset".into(), None, false)
                                    .tipped("A preset pairs a lead agent with helpers it can ask for advice or edits.")
                                    .on_click(cx.listener(|this, _, window, cx| this.manage_presets(true, window, cx))))
                            }).children(
                                presets.iter().enumerate().map(|(i, (name, preset))| {
                                    let needs = &preset.agents;
                                    let missing: Vec<String> = if w.usage_loaded {
                                        needs.iter().filter(|a| !signed_in.contains(a)).map(|a| crate::setup::agent_name(a)).collect()
                                    } else {
                                        Vec::new()
                                    };
                                    let marks = div().flex().flex_none().items_center().gap(px(theme::SPACE_6)).children(needs.iter().map(|a| {
                                        let out = w.usage_loaded && !signed_in.contains(a);
                                        agent_icon(a, RunKind::Run, theme::ICON_SM, if out { theme::attention() } else { theme::muted() })
                                    }));
                                    let usable = missing.is_empty();
                                    let row = menu_row(
                                        ("preset", i),
                                        Some(icon(Glyph::Preset, theme::ICON_SM, if usable { theme::text() } else { theme::muted() }).into_any_element()),
                                        name.clone(),
                                        None,
                                        *name == target,
                                    )
                                    .child(marks)
                                    .tooltip(fact_tip({
                                        let (name, preset) = (name.clone(), preset.clone());
                                        move || preset_facts(&name, &preset, &missing)
                                    }));
                                    if !usable {
                                        return row.text_color(theme::muted()).on_click(cx.listener(|this, _, _, cx| {
                                            this.run_menu = None;
                                            this.go(Page::Accounts, cx);
                                        }));
                                    }
                                    row.on_click({
                                        let value: Option<String> = Some(name.clone());
                                        cx.listener(move |this, _, _, cx| this.pick_run("agent", value.clone(), cx))
                                    })
                                }),
                            )
                        }),
                )
                .with_priority(2),
            )
        });
    // A preset names its own models, accounts and efforts.
    if preset {
        return div().flex().items_center().gap(px(theme::SPACE_2)).min_w_0().child(agent);
    }
    let model = div()
        .relative()
        .min_w_0()
        .child(
            picker("pick-model", on("model"))
                .flex_shrink(1.)
                .min_w_0()
                .child(model_label(models, run_model.as_deref()))
                .when(run_model.is_none() && !on("model"), |d| d.tipped(models.hint(&target)))
                .child(chevron())
                .on_click({
                    let dir = dir.clone();
                    let long = server.is_some_and(|s| s.models.len() > MODEL_SEARCH_FROM);
                    cx.listener(move |this, _, window, cx| {
                        this.toggle_picker(at, "model", &dir, cx);
                        // A long list opens with its search field ready to type in.
                        if long && this.run_menu == Some("model") {
                            this.model_query.update(cx, |field, cx| field.set_text("", cx));
                            let focus = this.model_query.read(cx).focus_handle(cx);
                            window.focus(&focus, cx);
                        }
                    })
                }),
        )
        .when(on("model"), |d| {
            let pick = std::rc::Rc::new(|this: &mut Shell, model: Option<String>, cx: &mut Context<Shell>| this.pick_run("model", model, cx));
            d.child(gpui::deferred(model_menu(&target, models, server, run_model.as_deref(), &shell.model_query, pick, cx)).with_priority(2))
        });
    let options = div()
        .relative()
        .flex_none()
        .child(
            picker("pick-options", on("options"))
                .px(px(theme::SPACE_6))
                .child(icon(Glyph::Options.at(if changed { State::Changed } else { State::Rest }), theme::ICON_SM, if changed { theme::cyan() } else { theme::body() }))
                .when(!on("options"), |d| d.tipped(if speed { "Account, speed and effort" } else { "Account and effort" }))
                .on_click({
                    let dir = dir.clone();
                    cx.listener(move |this, _, _, cx| this.toggle_picker(at, "options", &dir, cx))
                }),
        )
        .when(on("options"), |d| {
            d.child(
                gpui::deferred(
                    // The last control of the row, which ends at a side panel's right edge.
                    menu_left("menu-options", theme::MENU_PICKER, cx)
                        .when(speed, |d| d.max_h(px(412.)))
                        .child(menu_head("Account"))
                        .children(accounts.iter().enumerate().map(|(i, a)| {
                            let row = menu_row(
                                ("account", i),
                                None,
                                a.name.clone(),
                                // The account coop uses when none is picked says so, quietly.
                                if !a.ok { Some("signed out".to_string()) } else { a.default.then(|| "default".to_string()) },
                                account_now.as_deref() == Some(a.name.as_str()) || (account_now.is_none() && a.default),
                            );
                            // A signed-out account would only fail at start: it leads to Accounts,
                            // as a preset that needs a sign-in does.
                            if !a.ok {
                                let why = format!("Sign in to {} to use it. Opens Accounts.", a.name);
                                return row.text_color(theme::muted()).tipped(why).on_click(cx.listener(|this, _, _, cx| {
                                    this.run_menu = None;
                                    this.go(Page::Accounts, cx);
                                }));
                            }
                            // How much of each of its limits is left, under its name: the reason to
                            // pick one account over another.
                            let now = std::time::SystemTime::now();
                            let left: Vec<_> = a
                                .limits
                                .iter()
                                .filter_map(|l| {
                                    // A limit told in money says the amount left, not a share.
                                    let says = l.money().map(|(left, _)| format!("{left} left"));
                                    l.used.filter(|_| l.resets.is_none_or(|at| at > now)).map(|used| (l.label.clone(), used, says))
                                })
                                .take(3)
                                .collect();
                            let row = if left.is_empty() {
                                row
                            } else {
                                row.h_auto().py(px(theme::SPACE_6)).flex_wrap().child(
                                    div().w_full().pt(px(theme::SPACE_4)).flex().flex_col().gap(px(theme::SPACE_4)).children(left.into_iter().map(|(label, used, says)| {
                                        let (color, _) = limit_look(Some(used));
                                        div()
                                            .flex()
                                            .items_center()
                                            .gap(px(theme::SPACE_8))
                                            .type_xs()
                                            .text_color(theme::muted())
                                            .child(div().w(px(76.)).flex_none().clipped(label))
                                            .child(meter(used / 100.0, color).flex_1())
                                            .child(
                                                div()
                                                    .min_w(px(52.))
                                                    .flex_none()
                                                    .flex()
                                                    .justify_end()
                                                    .font_features(tnum())
                                                    .child(says.unwrap_or_else(|| format!("{:.0}% left", (100.0 - used).clamp(0.0, 100.0)))),
                                            )
                                    })),
                                )
                            };
                            row.on_click({
                                // The default account is picked as "none picked": it follows the default.
                                let value: Option<String> = (!a.default).then(|| a.name.clone());
                                cx.listener(move |this, _, _, cx| this.pick_run("account", value.clone(), cx))
                            })
                        }))
                        .child(div().my(px(theme::SPACE_4)).h(px(1.)).flex_none().bg(theme::rule()))
                        // A server such as OpenRouter has one speed: no row to choose from.
                        .when(speed && server.is_none(), |d| {
                            let spec = run_spec(&target, run_model.as_deref(), run_effort.as_deref(), run_account.as_deref());
                            let offered = shell
                                .project_threads
                                .values()
                                .find(|t| t.spec.dir == dir && t.current_spec().argv.last() == Some(&spec))
                                .and_then(|t| t.speeds());
                            d.child(menu_head("Speed"))
                                .child(speed_picker(target == "codex", run_speed, offered, cx))
                                .child(div().my(px(theme::SPACE_4)).h(px(1.)).flex_none().bg(theme::rule()))
                        })
                        .child(menu_head("Effort"))
                        .children(efforts.iter().enumerate().map(|(i, e)| {
                            // A menu row starts with a capital: "Extra high".
                            let name = crate::model::effort_name(e);
                            let name = name[..1].to_uppercase() + &name[1..];
                            menu_row(("effort", i), None, name, None, effort_now.as_deref() == Some(e.as_str())).on_click(
                                {
                                    let value: Option<String> = Some(e.to_string());
                                    cx.listener(move |this, _, _, cx| this.pick_run("effort", value.clone(), cx))
                                },
                            )
                        })),
                )
                .with_priority(2),
            )
        });
    div().flex().items_center().gap(px(theme::SPACE_2)).min_w_0().child(agent).child(model).child(options)
}

/// One card for writing to an agent: the message on top, and under it what the place adds
/// (such as which agent answers) and the button that sends. Return sends too. While the agent
/// works the button queues the message for after its answer, and a second button stops it.
pub fn message_box(
    tools: Option<Div>,
    input: gpui::Entity<crate::input::TextInput>,
    editing: bool,
    busy: bool,
    ready: bool,
    why: &'static str,
    send: impl Fn(&gpui::ClickEvent, &mut Window, &mut gpui::App) + 'static,
    stop: impl Fn(&gpui::ClickEvent, &mut Window, &mut gpui::App) + 'static,
) -> Div {
    let (id, glyph, hint) = if editing {
        ("message-save", Glyph::Ticked, "Saves the changes to the queued message\u{a0}\u{a0}⏎")
    } else if busy {
        ("message-queue", Glyph::Waits, "Queue, sent after this answer\u{a0}\u{a0}⏎")
    } else {
        ("message-send", Glyph::Send, "Send\u{a0}\u{a0}⏎")
    };
    let submit = if ready {
        compose_action(id, true)
            .bg(theme::amber())
            .hover(|s| s.bg(theme::amber_hover()))
            .child(icon(glyph, theme::ICON_MD, theme::on_accent()))
            .tipped(hint)
            .on_click(send)
    } else {
        compose_idle(id, glyph, why)
    };
    let actions =
        div().flex().gap(px(theme::SPACE_6)).child(submit).when(busy, |d| d.child(compose_stop("message-stop", "Stop the agent").on_click(stop)));
    compose_card(input, tools, actions, 12.)
}

pub(crate) fn compose_stop(id: &'static str, hint: &'static str) -> gpui::Stateful<Div> {
    compose_action(id, true)
        .bg(theme::white(0.10)) // wash: the Stop button in a message field, filled enough to read on the field
        .hover(|s| s.bg(theme::white(0.16))) // wash: the Stop button under the pointer
        .child(div().size(px(9.)).rounded(px(theme::RADIUS_2)).bg(theme::text()))
        .tipped(hint)
}

fn compose_action(id: &'static str, enabled: bool) -> gpui::Stateful<Div> {
    action_if(id, enabled).size(px(theme::HEIGHT_REGULAR)).flex().flex_none().items_center().justify_center().rounded(px(theme::RADIUS_8))
}

/// A message card's button that cannot be pressed now: the shared disabled look, framed as
/// `idle_button` is, so it never reads as a resting button.
fn compose_idle(id: &'static str, glyph: Glyph, why: &'static str) -> gpui::Stateful<Div> {
    disabled(compose_action(id, false).border_1().border_color(theme::ring()), why).child(icon(glyph, theme::ICON_MD, theme::text_disabled()))
}

pub(crate) fn compose_card(input: gpui::Entity<crate::input::TextInput>, tools: Option<Div>, act: impl IntoElement, bottom: f32) -> Div {
    let focus = input.clone();
    div()
        .rounded(px(theme::RADIUS_12))
        .bg(theme::inset())
        .border_1()
        .map(|d| crate::input::framed(d, &input, theme::border_field()))
        .cursor(gpui::CursorStyle::IBeam)
        // keys: Tab reaches the field
        .on_mouse_down(gpui::MouseButton::Left, move |_, window, cx| {
            window.focus(&focus.read(cx).focus_handle(cx), cx);
        })
        .child(div().px(px(theme::SPACE_16)).pt(px(theme::SPACE_12)).pb(px(bottom)).child(input))
        .child(div().pl(px(theme::SPACE_8)).pr(px(theme::SPACE_6)).pb(px(theme::SPACE_6)).flex().items_center().gap(px(theme::SPACE_8)).children(tools).child(div().flex_1()).child(act))
}

/// The message card for a note that is added, not sent: a plus where the arrow is.
pub fn note_box(
    input: gpui::Entity<crate::input::TextInput>,
    ready: bool,
    why: &'static str,
    does: &'static str,
    add: impl Fn(&gpui::ClickEvent, &mut Window, &mut gpui::App) + 'static,
) -> Div {
    let act = if ready {
        compose_action("note-add", true)
            .bg(theme::amber())
            .hover(|s| s.bg(theme::amber_hover()))
            .child(icon(Glyph::Add, theme::ICON_MD, theme::on_accent()))
            .tipped(does)
            .on_click(add)
    } else {
        compose_idle("note-add", Glyph::Add, why)
    };
    compose_card(input, None, act, 4.)
}

#[cfg(test)]
mod mark_tests {
    /// Four marks fit; past that three are drawn and the fourth place counts the rest.
    #[test]
    fn marks_past_four_count_the_rest() {
        assert_eq!(super::tile_marks(4), (4, 0));
        assert_eq!(super::tile_marks(9), (3, 6));
    }
}

#[cfg(test)]
mod menu_tests {
    use super::{menu_lift, menu_shift};

    #[test]
    fn a_menu_moves_left_to_stay_eight_points_inside_the_window() {
        // 230 wide from x 1234 in a 1440 window: 24 past the edge, moved 32 left.
        assert_eq!(menu_shift(1234., 1464., 0., 1440.), 32.);
        // Already moved: it stays where it is.
        assert_eq!(menu_shift(1202., 1432., 32., 1440.), 32.);
        // One that fits is not moved, and a moved one goes back once the window is wider.
        assert_eq!(menu_shift(100., 330., 0., 1440.), 0.);
        assert_eq!(menu_shift(1202., 1432., 32., 1600.), 0.);
        // Wider than the window: it keeps its left edge inside rather than its right.
        assert_eq!(menu_shift(20., 520., 0., 400.), 12.);
        // Past the left edge it moves right.
        assert_eq!(menu_shift(-10., 220., 0., 1440.), -18.);
    }

    #[test]
    fn a_menu_moves_up_to_stay_eight_points_above_the_bottom_edge() {
        // 160 tall from y 590 in a 720 window: 30 past the edge, moved 38 up.
        assert_eq!(menu_lift(590., 750., 0., 720.), 38.);
        // Already moved: it stays where it is; once the window is taller it goes back.
        assert_eq!(menu_lift(552., 712., 38., 720.), 38.);
        assert_eq!(menu_lift(552., 712., 38., 900.), 0.);
        // Taller than the window: its top stays inside, so every row from the first is reached.
        assert_eq!(menu_lift(300., 1100., 0., 720.), 292.);
        // A menu that opens upward past the top edge is never moved down by this.
        assert_eq!(menu_lift(-20., 200., 0., 720.), 0.);
    }
}
