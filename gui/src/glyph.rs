//! What an icon means. A view names the meaning, and the state it is in; only this file knows which
//! picture draws it, so one picture cannot stand for two meanings. The pictures live in
//! `theme::icon_svg`; the rule card `.agent/kb/rules/gui-one-icon-one-meaning.md` lists them.

macro_rules! glyphs {
    ($($variant:ident => $file:literal, $doc:literal;)*) => {
        #[derive(Clone, Copy, PartialEq, Eq, Debug)]
        pub enum Glyph {
            $(#[doc = $doc] $variant,)*
        }

        impl Glyph {
            #[cfg(any(test, feature = "shots"))]
            pub const ALL: &[Glyph] = &[$(Glyph::$variant,)*];

            /// The Lucide name `theme::icon_svg` answers to.
            pub fn file(self) -> &'static str {
                match self {
                    $(Glyph::$variant => $file,)*
                }
            }
        }
    };
}

glyphs! {
    // States
    Passed => "circle-check-big", "Passed or healthy: checks, a step, a box ready, signed in.";
    Failed => "x-circle", "Failed.";
    Warning => "alert", "A warning: something to look at that has not failed.";
    Info => "info", "Information: a notice, an info event.";
    Blocked => "ban", "Blocked: a task, or a host by a network rule.";
    ApprovalWaits => "shield-asks", "An approval waits.";
    Waits => "clock", "Queued, or waits for a time or another task.";
    Idle => "ring", "Not started, idle, skipped or cancelled.";
    Asks => "question", "A question waits for an answer.";
    TaskDone => "box-check", "A done task.";
    Ticked => "check", "A ticked item, a chosen row, copied.";
    Merged => "merge", "Merged, or to merge.";
    Loading => "spinner", "Loading.";
    // Things
    Overview => "overview", "The Overview page.";
    NeedsYou => "tray", "Needs you: what waits for a person.";
    Tasks => "tasks", "Tasks.";
    TaskClosed => "task-closed", "A task a commit closed, on the commit's row.";
    Diff => "diff", "Changes to review.";
    Network => "network", "The network.";
    Unattributed => "circle-dashed", "Traffic no rule or run accounts for.";
    Boxes => "box", "Boxes, and services in them.";
    Accounts => "accounts", "Accounts.";
    AllProjects => "layers", "All projects.";
    Preset => "blocks", "A preset of agents.";
    NativeRole => "corner-down-right", "A native role: a subagent inside the lead's own CLI.";
    PullRequest => "pull-request", "An open pull request.";
    PullRequestClosed => "pull-request-closed", "A closed pull request.";
    Branch => "branch", "A branch or worktree.";
    Fork => "fork", "A fork.";
    Commit => "commit", "A commit.";
    Unsigned => "stamp", "Commits that wait to be signed.";
    SignIn => "key", "A sign-in.";
    Usage => "gauge", "How much of a limit or a disk is used.";
    HighPriority => "flame", "High priority.";
    LowPriority => "snowflake", "Low priority, the cold side of `flame`.";
    Comment => "comment", "A comment or a conversation.";
    Console => "terminal", "The console, a command.";
    Background => "activity", "Background work: what the app runs on its own.";
    Loop => "loop-track", "A loop run.";
    Run => "box-run", "A plain run in a box: `coop run`, or a task's run.";
    Editor => "editor", "An editor session.";
    Agent => "bot", "An agent.";
    SuperAgent => "super-agent", "The Super Agent: the agent that sees the others.";
    Rules => "shield-rules", "Rules that protect: the network rules, a box's limits.";
    Memory => "chip", "Memory.";
    Bolt => "bolt", "A startup step.";
    Value => "banknote", "What the work is worth at API prices.";
    Attachment => "paperclip", "An attachment.";
    Picture => "image", "A picture or screenshot.";
    File => "file", "A file.";
    Files => "files", "Several files at once.";
    Folder => "folder", "A folder.";
    Ai => "sparkles", "AI writes or suggests.";
    Note => "dot", "A plain line in a list of events.";
    // Actions
    Push => "arrow-up-from-line", "Push, to push, traffic sent.";
    Fetch => "arrow-down-to-line", "Fetch, clone, traffic received.";
    Send => "send-horizontal", "Send a message.";
    Undo => "undo", "Undo.";
    Retry => "retry", "Try again, rework.";
    Add => "plus", "Add, zoom in.";
    Less => "minus", "Zoom out.";
    Discard => "trash", "Discard: destroys work.";
    Close => "x", "Close, remove from a list, clear.";
    Stop => "power", "Stop.";
    Start => "play", "Start.";
    Pause => "pause", "Pause.";
    Copy => "copy", "Copy.";
    Edit => "pencil", "Edit.";
    Search => "search", "Search.";
    Look => "eye", "Look at: a preview, a review, a consulting role, a screenshot already looked at.";
    OpenOutside => "external", "Opens outside the app.";
    GoTo => "arrow", "Goes to a page or a place.";
    FoldAll => "fold-all", "Folds every file, or unfolds them all.";
    Back => "arrow-left", "An arrow to the left, the pair of `GoTo`: what lies off the left edge, a branch that merges into the one on its left.";
    More => "more", "More actions.";
    Options => "sliders", "How a list is shown: what it holds and in what order.";
    Wrap => "wrap", "Wraps long lines.";
    Sidebar => "sidebar", "Shows or hides a side list.";
    Maximize => "maximize", "Covers the page.";
    Minimize => "minimize", "Returns to the drawer's size.";
    Dock => "panel-bottom-close", "Collapses a drawer to its tab below.";
    // Directions
    OpensBelow => "chevron-down", "Opens below: a menu, an open fold.";
    Left => "left", "Previous across.";
    Right => "right", "Next across, a closed fold.";
    Up => "up", "Previous down a list.";
    Down => "down", "Next down a list.";
    First => "chevrons-up", "The first line or message.";
    Last => "chevrons-down", "The last line or message.";
    SortAscending => "arrow-up-narrow-wide", "Sorted ascending: oldest first.";
    SortDescending => "arrow-down-wide-narrow", "Sorted descending: newest first.";
}

/// The state a picture shows. Each is a drawing of its own, never only a color, so a state is
/// still told apart with color removed. `Rest` is the picture's plain form.
#[derive(Clone, Copy, PartialEq, Eq, Debug)]
pub enum State {
    Rest,
    /// The toggle is off: the side list hidden, long lines not wrapped, every file folded.
    Off,
    /// The page shown now, in the rail.
    Chosen,
    /// Nothing waits (Needs you).
    Empty,
    /// The page shown now, with nothing waiting in it (Needs you).
    ChosenEmpty,
    /// The next press stops or kills.
    Armed,
    /// Done: copied, looked at.
    Done,
    /// Not looked at yet.
    Unseen,
    /// Open: a log shown, a list shown in full.
    Open,
    /// Changed from its defaults.
    Changed,
}

impl State {
    fn name(self) -> &'static str {
        match self {
            State::Rest => "rest",
            State::Off => "off",
            State::Chosen => "chosen",
            State::Empty => "empty",
            State::ChosenEmpty => "chosen-empty",
            State::Armed => "armed",
            State::Done => "done",
            State::Unseen => "unseen",
            State::Open => "open",
            State::Changed => "changed",
        }
    }
}

impl Glyph {
    /// The states this meaning shows besides `Rest`, each with a drawing of its own in
    /// `theme::icon_svg`. A test fails when one lacks its drawing.
    pub const fn states(self) -> &'static [State] {
        use State::*;
        match self {
            Glyph::Overview | Glyph::Tasks | Glyph::Diff | Glyph::Network | Glyph::Boxes | Glyph::Accounts | Glyph::AllProjects => &[Chosen],
            Glyph::NeedsYou => &[Empty, Chosen, ChosenEmpty],
            Glyph::Sidebar | Glyph::Wrap | Glyph::FoldAll => &[Off],
            Glyph::Look => &[Unseen, Done],
            Glyph::Copy => &[Done],
            Glyph::Console | Glyph::OpensBelow => &[Open],
            Glyph::Options => &[Changed],
            Glyph::Stop => &[Armed],
            _ => &[],
        }
    }

    /// This meaning in a state. A state it does not have draws its plain form.
    pub fn at(self, state: State) -> Drawn {
        Drawn { glyph: self, state: if self.states().contains(&state) { state } else { State::Rest } }
    }
}

/// A meaning in one of its states: what `ui::icon` draws.
#[derive(Clone, Copy, PartialEq, Eq, Debug)]
pub struct Drawn {
    pub glyph: Glyph,
    pub state: State,
}

impl From<Glyph> for Drawn {
    fn from(glyph: Glyph) -> Drawn {
        Drawn { glyph, state: State::Rest }
    }
}

impl From<Glyph> for Option<Drawn> {
    fn from(glyph: Glyph) -> Option<Drawn> {
        Some(glyph.into())
    }
}

impl Drawn {
    /// The name `theme::icon_svg` answers to: the file, and `@state` for a state.
    pub fn name(self) -> String {
        match self.state {
            State::Rest => self.glyph.file().to_string(),
            state => format!("{}@{}", self.glyph.file(), state.name()),
        }
    }

    /// The asset path `theme::Assets` serves.
    pub fn path(self) -> gpui::SharedString {
        format!("icons/{}.svg", self.name()).into()
    }
}

#[cfg(test)]
mod tests {
    use super::{Drawn, Glyph, State};

    /// The names `theme::icon_svg` answers to, read from its match arms.
    fn drawn() -> Vec<String> {
        let source = include_str!("theme.rs");
        let body = &source[source.find("fn icon_svg(").unwrap()..];
        let body = &body[..body.find("\n}\n").unwrap()];
        body.lines()
            .filter_map(|l| l.trim_start().strip_prefix('"'))
            .filter_map(|l| l.split_once("\" =>").map(|(name, _)| name.to_string()))
            .collect()
    }

    #[test]
    fn each_meaning_has_its_own_picture() {
        let mut seen = std::collections::HashMap::new();
        for glyph in Glyph::ALL {
            if let Some(other) = seen.insert(glyph.file(), glyph) {
                panic!("{other:?} and {glyph:?} both draw {}", glyph.file());
            }
        }
    }

    /// Every meaning in every state it claims.
    fn every_drawn() -> Vec<Drawn> {
        Glyph::ALL.iter().flat_map(|g| std::iter::once(Drawn::from(*g)).chain(g.states().iter().map(|s| g.at(*s)))).collect()
    }

    #[test]
    fn every_meaning_draws_and_every_drawing_has_a_meaning() {
        let drawn = drawn();
        assert!(drawn.len() > 50, "read too few pictures from icon_svg: {}", drawn.len());
        let wanted: Vec<String> = every_drawn().iter().map(|d| d.name()).collect();
        for name in &wanted {
            assert!(drawn.contains(name), "icon_svg has no {name}");
        }
        for name in &drawn {
            assert!(wanted.contains(name), "icon_svg draws {name}, which no Glyph means in any of its states");
        }
    }

    /// A state is a drawing of its own: two states of one meaning, or two meanings, never draw
    /// the same picture, so a state is told apart with color removed.
    #[test]
    fn every_state_has_its_own_drawing() {
        let mut seen = std::collections::HashMap::new();
        for d in every_drawn() {
            let svg = crate::theme::icon_svg(&d.name()).unwrap_or_else(|| panic!("{d:?} has no drawing"));
            if let Some(other) = seen.insert(svg, d) {
                panic!("{other:?} and {d:?} draw the same picture");
            }
        }
    }

    #[test]
    fn a_state_a_meaning_lacks_draws_its_plain_form() {
        assert_eq!(Glyph::Ticked.at(State::Off), Drawn::from(Glyph::Ticked));
        assert_eq!(Glyph::Sidebar.at(State::Off).name(), "sidebar@off");
    }

    /// Each line of `source` that builds an icon path itself instead of through `Glyph`.
    fn own_paths(source: &str) -> Vec<String> {
        source
            .lines()
            .enumerate()
            .filter(|(_, line)| line.contains("\"icons/"))
            .map(|(n, line)| format!("{}: {}", n + 1, line.trim()))
            .collect()
    }

    #[test]
    fn views_name_a_meaning_not_a_file() {
        let root = std::path::Path::new(env!("CARGO_MANIFEST_DIR")).join("src");
        let mut files = Vec::new();
        crate::theme::tests::sources(&root, &root, &mut files);
        let wrong: Vec<String> = files
            .iter()
            .filter(|(name, _)| name != "glyph.rs" && name != "theme.rs")
            .flat_map(|(name, source)| own_paths(source).into_iter().map(move |w| format!("{name}:{w}")))
            .collect();
        assert!(wrong.is_empty(), "draw an icon with ui::icon and a Glyph:\n{}", wrong.join("\n"));
    }

    #[test]
    fn own_icon_paths_are_found() {
        assert_eq!(own_paths("svg().path(\"icons/x.svg\")\nicon(Glyph::Close, 13., c)"), ["1: svg().path(\"icons/x.svg\")"]);
    }
}
