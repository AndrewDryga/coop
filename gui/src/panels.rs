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
    fn nothing_moves_under_a_top_layer() {
        assert_eq!(step(Page, [true; 4], true, true), None);
        assert_eq!(step(Page, [true; 4], false, true), None);
    }
}
