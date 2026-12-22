//! The window's panels: the parts Control-Tab moves the keyboard between.

/// A part of the window that takes the keyboard as a whole. There are never more than four.
#[derive(Clone, Copy, PartialEq, Eq, Debug, Default)]
pub enum Panel {
    /// The pages and the projects with their agents.
    Sidebar,
    /// The page's header controls and its list or board.
    #[default]
    Page,
    /// What the chosen row opened beside the page.
    Detail,
    /// The Super Agent and the console, when open.
    Drawer,
}

/// A list that is one Tab stop: the arrows move inside it.
#[derive(Clone, Copy, PartialEq, Eq, Debug)]
pub enum List {
    /// The sidebar's pages.
    Pages,
    /// The sidebar's projects with their agents.
    Projects,
    /// The page's own list or board.
    Main,
}

impl List {
    pub fn ix(self) -> usize {
        self as usize
    }
}

/// Where the arrows land on a board whose columns hold `lens` cards, from the card `row` of the
/// column `col`. Up and Down stay in the column and stop at its ends. Left and Right go to the
/// column beside it at the same height, or to its last card when it is shorter, and stop at the
/// first and the last column. Columns with no card are not in `lens`.
pub fn board_step(lens: &[usize], (col, row): (usize, usize), by: isize, sideways: bool) -> (usize, usize) {
    let Some(&len) = lens.get(col) else { return (col, row) };
    if !sideways {
        return (col, row_step(Some(row), by, len).unwrap_or(row));
    }
    let to = col.saturating_add_signed(by.signum()).min(lens.len() - 1);
    (to, row.min(lens[to].saturating_sub(1)))
}

/// Where a step of `by` rows lands in a list of `len` rows from the row `at`. It stops at both
/// ends. With no row chosen yet, a step down takes the first row and a step up the last, and a
/// jump as long as the list (Home, End) takes the first or the last.
pub fn row_step(at: Option<usize>, by: isize, len: usize) -> Option<usize> {
    if len == 0 {
        return None;
    }
    let last = len - 1;
    Some(match at {
        Some(i) => i.saturating_add_signed(by).min(last),
        None if by >= len as isize => last,
        None if by > 0 => 0,
        None if by <= -(len as isize) => 0,
        None => last,
    })
}

impl Panel {
    pub const ALL: [Panel; 4] = [Panel::Sidebar, Panel::Page, Panel::Detail, Panel::Drawer];

    pub fn ix(self) -> usize {
        self as usize
    }
}

/// The panel Control-Tab (or, backwards, Control-Shift-Tab) moves the keyboard to from `now`.
/// A panel the window does not show is skipped. Under a menu, a sheet or another top layer the
/// keys do nothing, and so they do when no other panel shows.
pub fn step(now: Panel, shown: [bool; 4], forward: bool, top_layer: bool) -> Option<Panel> {
    if top_layer {
        return None;
    }
    let n = Panel::ALL.len();
    (1..n).map(|by| Panel::ALL[(now.ix() + if forward { by } else { n - by }) % n]).find(|p| shown[p.ix()])
}

#[cfg(test)]
mod tests {
    use super::*;
    use Panel::*;

    #[test]
    fn control_tab_visits_the_panels_in_order() {
        let all = [true; 4];
        assert_eq!(step(Sidebar, all, true, false), Some(Page));
        assert_eq!(step(Page, all, true, false), Some(Detail));
        assert_eq!(step(Detail, all, true, false), Some(Drawer));
        assert_eq!(step(Drawer, all, true, false), Some(Sidebar));
        assert_eq!(step(Sidebar, all, false, false), Some(Drawer));
        assert_eq!(step(Page, all, false, false), Some(Sidebar));
    }

    #[test]
    fn a_panel_that_does_not_show_is_skipped() {
        // A page with no detail and a closed drawer: the sidebar and the page only.
        let two = [true, true, false, false];
        assert_eq!(step(Page, two, true, false), Some(Sidebar));
        assert_eq!(step(Sidebar, two, false, false), Some(Page));
        // An open drawer and no detail.
        let three = [true, true, false, true];
        assert_eq!(step(Page, three, true, false), Some(Drawer));
        assert_eq!(step(Drawer, three, false, false), Some(Page));
        // The keyboard was in a detail that closed: the keys still lead to a panel that shows.
        assert_eq!(step(Detail, two, true, false), Some(Sidebar));
        assert_eq!(step(Detail, two, false, false), Some(Page));
        // One panel alone, as on the first launch: nowhere to go.
        assert_eq!(step(Page, [false, true, false, false], true, false), None);
    }

    #[test]
    fn the_arrows_stop_at_both_ends_of_a_list() {
        assert_eq!(row_step(Some(2), 1, 5), Some(3));
        assert_eq!(row_step(Some(4), 1, 5), Some(4));
        assert_eq!(row_step(Some(0), -1, 5), Some(0));
        // Home and End, and a page of ten rows in a short list.
        assert_eq!(row_step(Some(3), isize::MIN, 5), Some(0));
        assert_eq!(row_step(Some(1), isize::MAX, 5), Some(4));
        assert_eq!(row_step(Some(1), 10, 5), Some(4));
        // With no row chosen yet.
        assert_eq!(row_step(None, 1, 5), Some(0));
        assert_eq!(row_step(None, -1, 5), Some(4));
        assert_eq!(row_step(None, isize::MAX, 5), Some(4));
        assert_eq!(row_step(None, isize::MIN, 5), Some(0));
        assert_eq!(row_step(None, 1, 0), None);
    }

    #[test]
    fn nothing_moves_under_a_top_layer() {
        assert_eq!(step(Page, [true; 4], true, true), None);
        assert_eq!(step(Page, [true; 4], false, true), None);
    }

    #[test]
    fn the_arrows_keep_to_the_board() {
        let lens = [3, 1, 4];
        // Up and Down stay in the column and stop at its ends.
        assert_eq!(board_step(&lens, (0, 0), 1, false), (0, 1));
        assert_eq!(board_step(&lens, (0, 2), 1, false), (0, 2));
        assert_eq!(board_step(&lens, (0, 0), -1, false), (0, 0));
        assert_eq!(board_step(&lens, (2, 1), isize::MAX, false), (2, 3));
        assert_eq!(board_step(&lens, (2, 3), isize::MIN, false), (2, 0));
        // Left and Right keep the height, or take the last card of a shorter column.
        assert_eq!(board_step(&lens, (0, 2), 1, true), (1, 0));
        assert_eq!(board_step(&lens, (1, 0), 1, true), (2, 0));
        assert_eq!(board_step(&lens, (2, 3), -1, true), (1, 0));
        // They stop at the first and the last column and do not wrap.
        assert_eq!(board_step(&lens, (0, 1), -1, true), (0, 1));
        assert_eq!(board_step(&lens, (2, 2), 1, true), (2, 2));
        // A place the board no longer has stays where it is.
        assert_eq!(board_step(&lens, (5, 0), 1, true), (5, 0));
    }
}
