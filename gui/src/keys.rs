//! The one table of the keys the window teaches. The keys line in the bottom bar, the ⌘/ guide's
//! first group and the held guide read it, and nothing else names a key in prose. A row that the
//! keymap binds names its keystroke and action, and a test fails when the two differ.

use crate::panels::Panel;
use crate::ui::{Page, Tab};

/// What has the keyboard, by the kind of thing it is: each has its own rows.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Place {
    Sidebar,
    Board,
    ReviewList,
    Needs,
    /// A page of cards: Overview, Network, Secrets.
    Cards,
    /// A page that is one list: Boxes, Accounts.
    Lists,
    Task,
    ForkDiff,
    ForkTab,
    /// An approval request.
    Request,
    Agent,
    Menu,
    Sheet,
}

/// One key of one place.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct Row {
    /// The caps as drawn: the glyphs `ui::shortcuts::glyphs` writes, or the word "type".
    pub keys: &'static str,
    /// What the key does there, for the guides.
    pub words: &'static str,
    /// The short words of the keys line, for a key a person would not guess. `None` for arrows,
    /// Tab alone and Return on an ordinary control: the line never names those.
    pub short: Option<&'static str>,
    /// The keystroke and the action the keymap binds it to, when it is bound.
    pub bound: Option<(&'static str, &'static str)>,
}

const fn row(keys: &'static str, words: &'static str) -> Row {
    Row { keys, words, short: None, bound: None }
}

const fn subtle(keys: &'static str, words: &'static str, short: &'static str) -> Row {
    Row { keys, words, short: Some(short), bound: None }
}

const fn bound(mut row: Row, stroke: &'static str, action: &'static str) -> Row {
    row.bound = Some((stroke, action));
    row
}

const ESC: (&str, &str) = ("escape", "Dismiss");
const MENU: Row = bound(subtle("⌃↩", "The row’s menu", "Menu"), "ctrl-enter", "RowMenu");
const ROW_BUTTONS: Row = bound(subtle("Tab", "The row’s buttons", "Row’s buttons"), "tab", "FocusNext");
const NEXT: Row = bound(row("Tab", "Next control"), "tab", "FocusNext");
const SEARCH: Row = subtle("type", "Search", "Search");

/// The rows of `place`, in the order the guides show them. Only keys that work there today.
pub fn rows(place: Place) -> &'static [Row] {
    const SIDEBAR: &[Row] = &[
        row("↑ ↓", "Move"),
        row("↩", "Open the row"),
        ROW_BUTTONS,
        bound(subtle("⌥↑ ⌥↓", "Reorder a project", "Reorder"), "alt-up", "MoveUp"),
    ];
    const BOARD: &[Row] = &[
        row("↑ ↓ ← →", "Move between cards"),
        row("↩", "Open the card"),
        bound(subtle("Space", "Select the card", "Pick"), "space", "PickStep"),
        MENU,
        bound(subtle("⌥↑ ⌥↓", "On the timeline: move a queued task", "Reorder"), "alt-up", "MoveUp"),
        NEXT,
        SEARCH,
    ];
    const REVIEW: &[Row] = &[
        row("↑ ↓", "Move, preview at right"),
        row("↩", "Open the fork"),
        row("← →", "Fold a project"),
        bound(subtle("Space", "Select a changed file", "Pick a file"), "space", "PickStep"),
        ROW_BUTTONS,
        SEARCH,
    ];
    const NEEDS: &[Row] = &[row("↑ ↓", "Move"), row("↩", "Open the item"), row("← →", "On the filters: switch"), ROW_BUTTONS];
    const CARDS: &[Row] = &[NEXT, row("↑ ↓", "In a list: move"), row("↩", "Open")];
    const LISTS: &[Row] = &[row("↑ ↓", "Move"), row("↩", "Open"), ROW_BUTTONS, row("↩", "In a log: select and copy its text")];
    const TASK: &[Row] = &[
        NEXT,
        row("↑ ↓", "Choose an option"),
        row("type", "Write the answer"),
        row("↩", "Send the answer"),
        bound(subtle("esc", "Back to the board", "Back"), ESC.0, ESC.1),
    ];
    const FORK_DIFF: &[Row] = &[
        row("← →", "On the tabs: switch"),
        NEXT,
        bound(row("↑ ↓", "In the diff: by line"), "down", "LineDown"),
        bound(subtle("⇧↓", "In the diff: select more lines", "Select lines"), "shift-down", "LineDownMore"),
        bound(row("↩", "Comment on the lines"), "enter", "LineComment"),
        bound(subtle("⌘C", "Copy the lines", "Copy lines"), "cmd-c", "LineCopy"),
        bound(subtle("esc", "Back to the list", "Back"), ESC.0, ESC.1),
    ];
    const FORK_TAB: &[Row] = &[
        row("← →", "On the tabs: switch"),
        NEXT,
        row("↩", "Press the focused button"),
        bound(subtle("esc", "Back to the list", "Back"), ESC.0, ESC.1),
    ];
    const REQUEST: &[Row] = &[
        bound(subtle("Tab", "Decline, then Approve", "Decline, then Approve"), "tab", "FocusNext"),
        row("↩", "Press the focused button"),
        bound(subtle("⌘↩", "Approve this request", "Approve this request"), "cmd-enter", "SendOrApprove"),
        bound(subtle("esc", "Back to Network", "Back"), ESC.0, ESC.1),
    ];
    const AGENT: &[Row] = &[
        row("↑ ↓", "In a log: scroll"),
        row("type", "Write the message"),
        row("↩", "Send"),
        NEXT,
        bound(subtle("esc", "Back to the page", "Back"), ESC.0, ESC.1),
    ];
    const MENU_OPEN: &[Row] = &[row("↑ ↓", "Move"), row("↩", "Choose"), bound(subtle("esc", "Close the menu", "Close"), ESC.0, ESC.1)];
    const SHEET: &[Row] = &[
        NEXT,
        row("← →", "In a row of options: move"),
        row("↩", "Press or choose"),
        bound(subtle("esc", "Close the sheet", "Close"), ESC.0, ESC.1),
    ];
    match place {
        Place::Sidebar => SIDEBAR,
        Place::Board => BOARD,
        Place::ReviewList => REVIEW,
        Place::Needs => NEEDS,
        Place::Cards => CARDS,
        Place::Lists => LISTS,
        Place::Task => TASK,
        Place::ForkDiff => FORK_DIFF,
        Place::ForkTab => FORK_TAB,
        Place::Request => REQUEST,
        Place::Agent => AGENT,
        Place::Menu => MENU_OPEN,
        Place::Sheet => SHEET,
    }
}

/// The two rows every keys line ends with: the way to the other panels and to the whole list.
pub const NEXT_PANEL: Row = bound(subtle("⌃Tab", "The next panel", "Next panel"), "ctrl-tab", "NextPanel");
pub const ALL_KEYS: Row = bound(subtle("⌘/", "Every key", "All keys"), "cmd-/", "Shortcuts");

/// The most keys the line names.
pub const LINE_MOST: usize = 4;

/// The keys line for `place`: the keys a person would not guess, at most `LINE_MOST`, as
/// (caps, words). A menu or a sheet keeps the keyboard, so it names no way to another panel.
pub fn line(place: Place) -> Vec<(&'static str, &'static str)> {
    let kept = !matches!(place, Place::Menu | Place::Sheet);
    let tail: Vec<Row> = kept.then_some(NEXT_PANEL).into_iter().chain([ALL_KEYS]).collect();
    let own = rows(place).iter().filter(|r| r.short.is_some()).take(LINE_MOST - tail.len());
    own.chain(tail.iter()).filter_map(|r| r.short.map(|short| (r.keys, short))).collect()
}

/// The place of the keyboard, from what is open and which panel has it.
pub fn place(page: Page, panel: Panel, tab: Tab, request: bool, menu: bool, sheet: bool) -> Place {
    match (sheet, menu, panel) {
        (true, _, _) => Place::Sheet,
        (_, true, _) => Place::Menu,
        (_, _, Panel::Sidebar) => Place::Sidebar,
        (_, _, Panel::Drawer) => Place::Agent,
        (_, _, Panel::Detail) => match page {
            Page::Tasks => Place::Task,
            Page::Review if tab == Tab::Files => Place::ForkDiff,
            Page::Review => Place::ForkTab,
            Page::Network if request => Place::Request,
            _ => of_page(page),
        },
        (_, _, Panel::Page) => of_page(page),
    }
}

fn of_page(page: Page) -> Place {
    match page {
        Page::Tasks => Place::Board,
        Page::Review => Place::ReviewList,
        Page::Needs => Place::Needs,
        Page::Overview | Page::Network | Page::Secrets => Place::Cards,
        Page::Boxes | Page::Accounts => Place::Lists,
    }
}

/// The ⌘/ guide's first group: the keys that work everywhere, as (caps, words).
pub const EVERYWHERE: &[Row] = &[
    bound(row("⌃Tab ⌃⇧Tab", "The next panel, the panel before"), "ctrl-shift-tab", "PreviousPanel"),
    bound(row("↑ ↓ ← →", "Move in a list, a board, tabs or a menu"), "up", "StepUp"),
    bound(row("Tab ⇧Tab", "The next control; from a row, its buttons"), "shift-tab", "FocusPrevious"),
    bound(row("↩", "Open the row and go into it, or press the button"), "enter", "OpenStep"),
    row("Space", "Press the button or the switch"),
    bound(row("esc", "One step back"), ESC.0, ESC.1),
    MENU,
    row("type", "Start the list’s search"),
];

/// The held guide's bottom row: the keys that work in every panel, by their short words.
pub const GUIDE_EVERYWHERE: &[Row] = &[
    NEXT_PANEL,
    bound(subtle("⌃1 – ⌃8", "Go to a page", "Pages"), "ctrl-1", "GoOverview"),
    bound(subtle("⌘P", "Go to anything", "Go to"), "cmd-p", "QuickSwitch"),
    bound(subtle("⌘N", "A new task", "New task"), "cmd-n", "NewTask"),
    bound(subtle("⌘F", "Search", "Search"), "cmd-f", "Find"),
    bound(subtle("⌘J", "Ask the agent", "Agent"), "cmd-j", "AskAgent"),
    ALL_KEYS,
];

/// The actions whose only line in the ⌘/ guide is a row of `EVERYWHERE`.
#[cfg(test)]
pub const EVERYWHERE_ACTIONS: &[&str] = &["NextPanel", "PreviousPanel", "RowMenu", "FocusNext", "FocusPrevious"];

#[cfg(test)]
mod tests {
    use super::*;

    const PLACES: [Place; 13] = [
        Place::Sidebar,
        Place::Board,
        Place::ReviewList,
        Place::Needs,
        Place::Cards,
        Place::Lists,
        Place::Task,
        Place::ForkDiff,
        Place::ForkTab,
        Place::Request,
        Place::Agent,
        Place::Menu,
        Place::Sheet,
    ];

    fn every_row() -> Vec<Row> {
        PLACES.iter().flat_map(|p| rows(*p).iter().copied()).chain(EVERYWHERE.iter().copied()).chain(GUIDE_EVERYWHERE.iter().copied()).chain([NEXT_PANEL, ALL_KEYS]).collect()
    }

    /// A row the keymap binds shows the key the keymap has: the table cannot drift from it.
    #[test]
    fn every_bound_row_matches_the_keymap() {
        let keys = crate::window_keys();
        for row in every_row() {
            let Some((stroke, action)) = row.bound else { continue };
            let parsed = gpui::Keystroke::parse(stroke).unwrap();
            let binding = keys.iter().find(|b| b.match_keystrokes(std::slice::from_ref(&parsed)) == Some(false) && b.action().name().ends_with(action));
            assert!(binding.is_some(), "{stroke} is not bound to {action}, which the row “{}” says", row.words);
            let glyphs = crate::ui::shortcuts::glyphs(&gpui::KeybindingKeystroke::from_keystroke(parsed));
            // An arrow row shows its arrows side by side; any other row shows the key as the keymap writes it.
            let arrow = ["↑", "↓", "←", "→"].contains(&glyphs.as_str());
            assert!(row.keys.split_whitespace().any(|cap| cap == glyphs) || (arrow && row.keys.contains(&glyphs)), "“{}” shows {}, the keymap has {glyphs}", row.words, row.keys);
        }
    }

    /// The line names at most four keys, never arrows, Tab alone as "Next control" or a plain
    /// Return, and always ends with the way to every key.
    #[test]
    fn the_line_names_only_what_a_person_would_not_guess() {
        for place in PLACES {
            let line = line(place);
            assert!(line.len() <= LINE_MOST && !line.is_empty(), "{place:?}: {line:?}");
            assert_eq!(line.last(), Some(&("⌘/", "All keys")), "{place:?}");
            for (keys, words) in &line {
                // A plain arrow is never named; Shift with one is a key a person would not guess.
                assert!(!keys.split_whitespace().any(|cap| ["↑", "↓", "←", "→"].contains(&cap)), "{place:?} names arrows");
                assert!(*keys != "↩" && *words != "Next control", "{place:?} names {keys} {words}");
            }
        }
        assert_eq!(line(Place::Board), [("Space", "Pick"), ("⌃↩", "Menu"), ("⌃Tab", "Next panel"), ("⌘/", "All keys")]);
        assert_eq!(line(Place::ReviewList), [("Space", "Pick a file"), ("Tab", "Row’s buttons"), ("⌃Tab", "Next panel"), ("⌘/", "All keys")]);
        assert_eq!(line(Place::Sidebar), [("Tab", "Row’s buttons"), ("⌥↑ ⌥↓", "Reorder"), ("⌃Tab", "Next panel"), ("⌘/", "All keys")]);
        // A menu and a sheet keep the keyboard: no way to another panel is named.
        assert_eq!(line(Place::Sheet), [("esc", "Close"), ("⌘/", "All keys")]);
        assert_eq!(line(Place::Menu), [("esc", "Close"), ("⌘/", "All keys")]);
        // The request names the way to Approve and what Command-Return does, and grants nothing.
        assert_eq!(line(Place::Request)[..2], [("Tab", "Decline, then Approve"), ("⌘↩", "Approve this request")]);
    }

    /// Each action the ⌘/ guide leaves to the table has its key drawn in one of the table's rows.
    #[test]
    fn the_guides_first_group_shows_the_keys_it_stands_for() {
        let keys = crate::window_keys();
        for action in EVERYWHERE_ACTIONS {
            let binding = keys.iter().find(|b| b.action().name().ends_with(action)).unwrap_or_else(|| panic!("{action} has no key"));
            let glyphs: String = binding.keystrokes().iter().map(crate::ui::shortcuts::glyphs).collect();
            assert!(EVERYWHERE.iter().any(|r| r.keys.split_whitespace().any(|cap| cap == glyphs)), "{action} ({glyphs}) is in no row");
        }
    }

    #[test]
    fn the_place_follows_what_is_open() {
        let at = |page, panel| place(page, panel, Tab::Summary, false, false, false);
        assert_eq!(at(Page::Tasks, Panel::Page), Place::Board);
        assert_eq!(at(Page::Tasks, Panel::Detail), Place::Task);
        assert_eq!(at(Page::Review, Panel::Detail), Place::ForkTab);
        assert_eq!(place(Page::Review, Panel::Detail, Tab::Files, false, false, false), Place::ForkDiff);
        assert_eq!(at(Page::Network, Panel::Detail), Place::Cards);
        assert_eq!(place(Page::Network, Panel::Detail, Tab::Summary, true, false, false), Place::Request);
        // A request open on another page's detail is no request card: only Network shows one.
        assert_eq!(place(Page::Tasks, Panel::Page, Tab::Summary, true, false, false), Place::Board);
        assert_eq!(at(Page::Boxes, Panel::Sidebar), Place::Sidebar);
        assert_eq!(at(Page::Boxes, Panel::Drawer), Place::Agent);
        // What keeps the keyboard wins over the panel under it, a sheet over a menu.
        assert_eq!(place(Page::Tasks, Panel::Page, Tab::Summary, false, true, false), Place::Menu);
        assert_eq!(place(Page::Tasks, Panel::Page, Tab::Summary, false, true, true), Place::Sheet);
    }
}
