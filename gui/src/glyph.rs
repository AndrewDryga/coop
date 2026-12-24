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
    Told => "lightbulb", "co:op told the agent something by itself.";
    Blocked => "ban", "Blocked: a task, or a host by a network rule.";
    ApprovalWaits => "shield-asks", "An approval waits.";
    Waits => "clock", "Queued, or waits for a time or another task.";
    Idle => "ring", "Not started, idle, skipped or cancelled.";
    Asks => "question", "A question waits for an answer.";
    TaskDone => "box-check", "A done task.";
    Ticked => "check", "A ticked item, a chosen row, copied.";
    Merged => "merge", "Merged, or to merge.";
    Loading => "spinner", "Loading.";
    Checking => "pipeline", "A remote check that is running.";
    // Things
    Overview => "overview", "The Overview page.";
    NeedsYou => "tray", "Needs you: what waits for a person.";
    Tasks => "tasks", "Tasks.";
    TaskClosed => "task-closed", "A task a commit closed, on the commit’s row.";
    Diff => "diff", "Changes to review.";
    Network => "network", "The network.";
    Unattributed => "circle-dashed", "Traffic no rule or run accounts for.";
    Boxes => "box", "Boxes, and services in them.";
    Accounts => "accounts", "Accounts.";
    Loadout => "backpack", "What agents are given to work with: MCP servers, skills, secrets, SSH servers.";
    McpServer => "plug", "An MCP server.";
    Skill => "book-open", "A skill: instructions agents open when they need them.";
    Server => "server", "A server agents sign in to over SSH.";
    AllProjects => "layers", "All projects.";
    Preset => "blocks", "A preset of agents.";
    NativeRole => "corner-down-right", "A native role: a subagent inside the lead’s own CLI.";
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
    Background => "activity", "Background work: what the app runs without being asked.";
    Loop => "loop-track", "A loop run.";
    Run => "box-run", "A plain run in a box: `coop run`, or a task’s run.";
    Editor => "editor", "An editor session.";
    Agent => "bot", "An agent.";
    SuperAgent => "super-agent", "The Super Agent: the agent that sees the others.";
    Rules => "shield-rules", "Rules that protect: the network rules, a box’s limits.";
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
    SendAll => "send-all", "Send every queued message now.";
    SendAgain => "send-again", "Go on sending a paused queue.";
    Mic => "mic", "Dictate a message.";
    Undo => "undo", "Undo.";
    Reply => "reply", "Reply to a passage.";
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
    Settings => "settings", "The app’s general settings.";
    Keyboard => "keyboard", "The keyboard and its shortcuts.";
    Options => "sliders", "How a list is shown: what it holds and in what order.";
    Wrap => "wrap", "Wraps long lines.";
    Sidebar => "sidebar", "Shows or hides a side list.";
    Maximize => "maximize", "Full size.";
    Minimize => "minimize", "Drawer size.";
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
    /// At work: the picture a motion moves, and its still form (an agent's three eyes).
    Working,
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
            State::Working => "working",
        }
    }
}

impl Glyph {
    /// The states this meaning shows besides `Rest`, each with a drawing of its own in
    /// `theme::icon_svg`. A test fails when one lacks its drawing.
    pub const fn states(self) -> &'static [State] {
        use State::*;
        match self {
            Glyph::Overview | Glyph::Tasks | Glyph::Diff | Glyph::Network | Glyph::Boxes | Glyph::Accounts | Glyph::Loadout | Glyph::AllProjects => &[Chosen],
            Glyph::NeedsYou => &[Empty, Chosen, ChosenEmpty],
            Glyph::Sidebar | Glyph::Wrap | Glyph::FoldAll => &[Off],
            Glyph::Look => &[Unseen, Done],
            Glyph::Copy => &[Done],
            Glyph::Console | Glyph::OpensBelow => &[Open],
            Glyph::Options => &[Changed],
            Glyph::Stop => &[Armed],
            Glyph::Agent => &[Working],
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

/// The timings of every motion, in seconds: one small named set, not a number per icon.
pub mod timing {
    /// One thing travels out and the next follows: a push, a fetch, a send.
    pub const TRAVEL: f32 = 1.1;
    /// A bright stretch runs along a line, then rests for the last fifth.
    pub const FLOW: f32 = 1.5;
    /// One whole turn.
    pub const TURN: f32 = 1.1;
    /// There and back: a part drawn, lit or grown, then let go.
    pub const BREATH: f32 = 1.8;
}

/// How a picture moves while its work runs. Each moves one property of one part of the
/// picture's own drawing (`parts` index its elements in `theme::icon_svg`), starts and ends on
/// the resting picture, and has a still form for an unfocused window and for Reduce Motion that
/// differs in shape from the resting picture.
#[derive(Clone, Copy, PartialEq, Debug)]
pub enum Motion {
    /// The parts travel `way` units and fade as they leave; the next enters behind them
    /// (`timing::TRAVEL`). Still: the `echo` parts drawn again 5 units behind.
    Travel { parts: &'static [usize], way: (f32, f32), echo: &'static [usize] },
    /// A bright stretch runs along one part (`timing::FLOW`). Still: the part faint, with a
    /// bead resting halfway along it.
    Flow { part: usize },
    /// The whole picture turns (`timing::TURN`). Still: turned half way.
    Turn,
    /// The parts draw from their middle outward and back (`timing::BREATH`). Still: without the
    /// first of them.
    Draw { parts: &'static [usize] },
    /// The parts light one after another (`timing::BREATH`), in the `Working` picture. Still: all lit.
    Blink { parts: &'static [usize] },
    /// The parts grow and shrink about their middle (`timing::BREATH`). Still: grown, and the
    /// first element filled.
    Breathe { parts: &'static [usize] },
}

impl Glyph {
    /// How this meaning moves while its work runs; None for a meaning that is never work under
    /// way. `charts::working` draws it, and draws the pulse for a meaning with none.
    pub const fn motion(self) -> Option<Motion> {
        Some(match self {
            Glyph::Push => Motion::Travel { parts: &[0, 1], way: (0., -8.), echo: &[0] },
            Glyph::Fetch => Motion::Travel { parts: &[0, 1], way: (0., 8.), echo: &[1] },
            Glyph::Send => Motion::Travel { parts: &[0, 1], way: (8., 0.), echo: &[0] },
            Glyph::Merged => Motion::Flow { part: 2 },
            Glyph::Loop => Motion::Flow { part: 0 },
            Glyph::Background => Motion::Flow { part: 0 },
            Glyph::Loading => Motion::Turn,
            Glyph::Checking => Motion::Flow { part: 2 },
            Glyph::Boxes => Motion::Draw { parts: &[1, 2] },
            Glyph::Agent => Motion::Blink { parts: &[4, 5, 6] },
            Glyph::Ai => Motion::Breathe { parts: &[1, 2] },
            _ => return None,
        })
    }

    /// The picture a motion moves: its `Working` drawing when it has one.
    pub fn moving(self) -> Drawn {
        if self.states().contains(&State::Working) { self.at(State::Working) } else { self.into() }
    }
}

/// One element of a picture as straight pieces on the 24-unit grid, read from its SVG so a
/// canvas draws the very lines the mask does.
#[derive(Clone, Debug, PartialEq)]
pub struct Element {
    pub lines: Vec<Vec<(f32, f32)>>,
    pub filled: bool,
    /// Drawn faint in the picture (`stroke-opacity`), as the loading ring's track.
    pub faint: bool,
}

/// The elements of a picture, in the order its SVG draws them.
pub fn elements(drawn: Drawn) -> Vec<Element> {
    let Some(svg) = crate::theme::icon_svg(&drawn.name()) else { return Vec::new() };
    let mut out = Vec::new();
    // The root <svg> tag carries the shared stroke; every later tag is an element or a group.
    for tag in svg.split('<').skip(2) {
        let (kind, rest) = tag.split_once(|c: char| c.is_whitespace() || c == '/' || c == '>').unwrap_or((tag, ""));
        let rest = format!(" {rest}");
        let attr = |name: &str| {
            let key = format!(" {name}=\""); // text: an SVG attribute
            let from = rest.find(&key)? + key.len();
            rest[from..].split('"').next().map(str::to_string)
        };
        let num = |name: &str, or: f32| attr(name).and_then(|v| v.parse().ok()).unwrap_or(or);
        let lines = match kind {
            "path" => path(&attr("d").unwrap_or_default()),
            "circle" => vec![ellipse((num("cx", 0.), num("cy", 0.)), num("r", 0.))],
            "rect" => vec![rect(num("x", 0.), num("y", 0.), num("width", 0.), num("height", 0.), num("rx", 0.))],
            "line" => vec![vec![(num("x1", 0.), num("y1", 0.)), (num("x2", 0.), num("y2", 0.))]],
            "polyline" => vec![numbers(&attr("points").unwrap_or_default()).chunks(2).filter(|p| p.len() == 2).map(|p| (p[0], p[1])).collect()],
            _ => continue,
        };
        let filled = attr("fill").is_some_and(|f| f != "none");
        out.push(Element { lines, filled, faint: attr("stroke-opacity").is_some() });
    }
    out
}

/// The numbers in SVG path or points data, where `.5.5` is two numbers and `1-2` is two.
fn numbers(text: &str) -> Vec<f32> {
    let mut out = Vec::new();
    let mut cur = String::new();
    let flush = |cur: &mut String, out: &mut Vec<f32>| {
        if let Ok(n) = cur.parse() {
            out.push(n);
        }
        cur.clear();
    };
    for c in text.chars() {
        match c {
            '0'..='9' => cur.push(c),
            '.' if cur.contains('.') => {
                flush(&mut cur, &mut out);
                cur.push('.');
            }
            '.' => cur.push('.'),
            '-' | '+' if !cur.is_empty() && !cur.ends_with('e') => {
                flush(&mut cur, &mut out);
                cur.push(c);
            }
            '-' | '+' | 'e' => cur.push(c),
            _ => flush(&mut cur, &mut out),
        }
    }
    flush(&mut cur, &mut out);
    out
}

fn ellipse(c: (f32, f32), r: f32) -> Vec<(f32, f32)> {
    (0..=48).map(|i| i as f32 / 48. * std::f32::consts::TAU).map(|a| (c.0 + r * a.cos(), c.1 + r * a.sin())).collect()
}

fn rect(x: f32, y: f32, w: f32, h: f32, r: f32) -> Vec<(f32, f32)> {
    let r = r.min(w / 2.).min(h / 2.);
    let mut out = Vec::new();
    let corner = |out: &mut Vec<(f32, f32)>, cx: f32, cy: f32, from: f32| {
        for i in 0..=6 {
            let a = (from + i as f32 * 15.).to_radians();
            out.push((cx + r * a.cos(), cy + r * a.sin()));
        }
    };
    corner(&mut out, x + w - r, y + r, -90.);
    corner(&mut out, x + w - r, y + h - r, 0.);
    corner(&mut out, x + r, y + h - r, 90.);
    corner(&mut out, x + r, y + r, 180.);
    out.push(out[0]);
    out
}

/// SVG path data as straight pieces: M L H V C S Q A Z, absolute and relative.
fn path(d: &str) -> Vec<Vec<(f32, f32)>> {
    let mut lines: Vec<Vec<(f32, f32)>> = Vec::new();
    let mut at = (0f32, 0f32);
    let mut start = at;
    let mut last_ctrl: Option<(f32, f32)> = None;
    let mut rest = d;
    while let Some(pos) = rest.find(|c: char| c.is_ascii_alphabetic() && c != 'e') {
        let cmd = rest[pos..].chars().next().unwrap_or('Z');
        let body = &rest[pos + 1..];
        let end = body.find(|c: char| c.is_ascii_alphabetic() && c != 'e').unwrap_or(body.len());
        let n = numbers(&body[..end]);
        rest = &body[end..];
        let rel = cmd.is_ascii_lowercase();
        let off = |p: (f32, f32), at: (f32, f32)| if rel { (p.0 + at.0, p.1 + at.1) } else { p };
        let arity = match cmd.to_ascii_uppercase() {
            'M' | 'L' | 'T' => 2,
            'H' | 'V' => 1,
            'C' => 6,
            'S' | 'Q' => 4,
            'A' => 7,
            _ => 0,
        };
        if arity == 0 {
            if let Some(line) = lines.last_mut() {
                line.push(start);
            }
            at = start;
            continue;
        }
        for (k, a) in n.chunks(arity).filter(|a| a.len() == arity).enumerate() {
            let mut ctrl = None;
            match cmd.to_ascii_uppercase() {
                'M' if k == 0 => {
                    at = off((a[0], a[1]), at);
                    start = at;
                    lines.push(vec![at]);
                }
                'M' | 'L' | 'T' => {
                    at = off((a[0], a[1]), at);
                    push(&mut lines, at);
                }
                'H' => {
                    at = (if rel { at.0 + a[0] } else { a[0] }, at.1);
                    push(&mut lines, at);
                }
                'V' => {
                    at = (at.0, if rel { at.1 + a[0] } else { a[0] });
                    push(&mut lines, at);
                }
                'C' | 'S' | 'Q' => {
                    let (c1, c2, to) = match cmd.to_ascii_uppercase() {
                        'C' => (off((a[0], a[1]), at), off((a[2], a[3]), at), off((a[4], a[5]), at)),
                        'S' => (last_ctrl.map(|c| (2. * at.0 - c.0, 2. * at.1 - c.1)).unwrap_or(at), off((a[0], a[1]), at), off((a[2], a[3]), at)),
                        _ => {
                            let q = off((a[0], a[1]), at);
                            let to = off((a[2], a[3]), at);
                            ((at.0 + 2. / 3. * (q.0 - at.0), at.1 + 2. / 3. * (q.1 - at.1)), (to.0 + 2. / 3. * (q.0 - to.0), to.1 + 2. / 3. * (q.1 - to.1)), to)
                        }
                    };
                    for i in 1..=12 {
                        let t = i as f32 / 12.;
                        let u = 1. - t;
                        let p = |a: f32, b: f32, c: f32, d: f32| u * u * u * a + 3. * u * u * t * b + 3. * u * t * t * c + t * t * t * d;
                        push(&mut lines, (p(at.0, c1.0, c2.0, to.0), p(at.1, c1.1, c2.1, to.1)));
                    }
                    ctrl = Some(c2);
                    at = to;
                }
                _ => {
                    let to = off((a[5], a[6]), at);
                    for p in arc(at, (a[0], a[1]), a[2], a[3] != 0., a[4] != 0., to) {
                        push(&mut lines, p);
                    }
                    at = to;
                }
            }
            last_ctrl = ctrl;
        }
    }
    lines
}

fn push(lines: &mut Vec<Vec<(f32, f32)>>, p: (f32, f32)) {
    match lines.last_mut() {
        Some(line) => line.push(p),
        None => lines.push(vec![p]),
    }
}

/// An SVG arc from `from` to `to` as points after `from`, by the endpoint-to-center conversion of
/// the SVG specification (F.6.5).
fn arc(from: (f32, f32), radii: (f32, f32), rotation: f32, large: bool, sweep: bool, to: (f32, f32)) -> Vec<(f32, f32)> {
    let (mut rx, mut ry) = (radii.0.abs(), radii.1.abs());
    if rx == 0. || ry == 0. || from == to {
        return vec![to];
    }
    let (sin, cos) = rotation.to_radians().sin_cos();
    let (dx, dy) = ((from.0 - to.0) / 2., (from.1 - to.1) / 2.);
    let (x1, y1) = (cos * dx + sin * dy, -sin * dx + cos * dy);
    let scale = (x1 * x1) / (rx * rx) + (y1 * y1) / (ry * ry);
    if scale > 1. {
        rx *= scale.sqrt();
        ry *= scale.sqrt();
    }
    let num = rx * rx * ry * ry - rx * rx * y1 * y1 - ry * ry * x1 * x1;
    let den = rx * rx * y1 * y1 + ry * ry * x1 * x1;
    let mut k = (num / den).max(0.).sqrt();
    if large == sweep {
        k = -k;
    }
    let (cx1, cy1) = (k * rx * y1 / ry, -k * ry * x1 / rx);
    let (cx, cy) = (cos * cx1 - sin * cy1 + (from.0 + to.0) / 2., sin * cx1 + cos * cy1 + (from.1 + to.1) / 2.);
    let angle = |ux: f32, uy: f32| uy.atan2(ux);
    let a1 = angle((x1 - cx1) / rx, (y1 - cy1) / ry);
    let mut delta = angle((-x1 - cx1) / rx, (-y1 - cy1) / ry) - a1;
    if sweep && delta < 0. {
        delta += std::f32::consts::TAU;
    } else if !sweep && delta > 0. {
        delta -= std::f32::consts::TAU;
    }
    let steps = ((delta.abs() / std::f32::consts::TAU) * 48.).ceil().max(2.) as usize;
    (1..=steps)
        .map(|i| {
            let a = a1 + delta * i as f32 / steps as f32;
            let (x, y) = (rx * a.cos(), ry * a.sin());
            (cos * x - sin * y + cx, sin * x + cos * y + cy)
        })
        .collect()
}

/// A motion's still form as elements: the resting picture changed in shape, never only in color.
pub fn still_form(glyph: Glyph) -> Vec<Element> {
    let mut parts = elements(glyph.moving());
    match glyph.motion() {
        Some(Motion::Travel { way, echo, .. }) => {
            let len = (way.0 * way.0 + way.1 * way.1).sqrt().max(1e-3);
            let (dx, dy) = (-way.0 / len * 5., -way.1 / len * 5.);
            let echoes: Vec<Element> = echo.iter().filter_map(|i| parts.get(*i)).map(|e| moved(e, dx, dy)).collect();
            parts.extend(echoes);
        }
        Some(Motion::Flow { part }) => {
            if let Some(e) = parts.get_mut(part) {
                e.faint = true;
                if let Some(p) = e.lines.first().and_then(|l| along(l, 0.5)) {
                    parts.push(Element { lines: vec![ellipse(p, 3.)], filled: true, faint: false });
                }
            }
        }
        Some(Motion::Turn) => parts = parts.iter().map(|e| turned(e, std::f32::consts::PI)).collect(),
        Some(Motion::Draw { parts: drawn }) => {
            if let Some(first) = drawn.first().filter(|i| **i < parts.len()) {
                parts.remove(*first);
            }
        }
        Some(Motion::Blink { .. }) | None => {}
        Some(Motion::Breathe { parts: grown }) => {
            for i in grown {
                if let Some(e) = parts.get_mut(*i) {
                    *e = scaled(e, 1.5);
                }
            }
            if let Some(e) = parts.first_mut() {
                e.filled = true;
            }
        }
    }
    parts
}

pub fn moved(e: &Element, dx: f32, dy: f32) -> Element {
    Element { lines: e.lines.iter().map(|l| l.iter().map(|(x, y)| (x + dx, y + dy)).collect()).collect(), ..e.clone() }
}

/// Turned about the grid's middle.
pub fn turned(e: &Element, angle: f32) -> Element {
    let (sin, cos) = angle.sin_cos();
    let turn = |(x, y): (f32, f32)| (12. + (x - 12.) * cos - (y - 12.) * sin, 12. + (x - 12.) * sin + (y - 12.) * cos);
    Element { lines: e.lines.iter().map(|l| l.iter().map(|p| turn(*p)).collect()).collect(), ..e.clone() }
}

/// Grown about its own middle.
pub fn scaled(e: &Element, k: f32) -> Element {
    let all: Vec<(f32, f32)> = e.lines.iter().flatten().copied().collect();
    let n = all.len().max(1) as f32;
    let (cx, cy) = (all.iter().map(|p| p.0).sum::<f32>() / n, all.iter().map(|p| p.1).sum::<f32>() / n);
    Element { lines: e.lines.iter().map(|l| l.iter().map(|(x, y)| (cx + (x - cx) * k, cy + (y - cy) * k)).collect()).collect(), ..e.clone() }
}

/// The point a fraction of the way along a line.
pub fn along(line: &[(f32, f32)], frac: f32) -> Option<(f32, f32)> {
    let total: f32 = line.windows(2).map(|w| dist(w[0], w[1])).sum();
    let mut left = total * frac.clamp(0., 1.);
    for w in line.windows(2) {
        let d = dist(w[0], w[1]);
        if left <= d && d > 0. {
            let t = left / d;
            return Some((w[0].0 + (w[1].0 - w[0].0) * t, w[0].1 + (w[1].1 - w[0].1) * t));
        }
        left -= d;
    }
    line.last().copied()
}

/// The stretch of a line between two fractions of its length.
pub fn stretch(line: &[(f32, f32)], from: f32, to: f32) -> Vec<(f32, f32)> {
    let total: f32 = line.windows(2).map(|w| dist(w[0], w[1])).sum();
    let (from, to) = (total * from.clamp(0., 1.), total * to.clamp(0., 1.));
    let mut out = Vec::new();
    let mut walked = 0.;
    for w in line.windows(2) {
        let d = dist(w[0], w[1]);
        let at = |len: f32| {
            let t = if d > 0. { ((len - walked) / d).clamp(0., 1.) } else { 0. };
            (w[0].0 + (w[1].0 - w[0].0) * t, w[0].1 + (w[1].1 - w[0].1) * t)
        };
        if walked + d >= from && walked <= to {
            if out.is_empty() {
                out.push(at(from.max(walked)));
            }
            out.push(at(to.min(walked + d)));
        }
        walked += d;
    }
    out
}

fn dist(a: (f32, f32), b: (f32, f32)) -> f32 {
    ((b.0 - a.0).powi(2) + (b.1 - a.1).powi(2)).sqrt()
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

    /// Every glyph that moves has a still form that differs in shape from its resting picture,
    /// and the parts its motion moves exist in its drawing.
    #[test]
    fn every_motion_has_a_still_form_of_its_own() {
        use super::{Motion, elements, still_form};
        let moving: Vec<&Glyph> = Glyph::ALL.iter().filter(|g| g.motion().is_some()).collect();
        assert!(moving.len() >= 10, "too few motions: {}", moving.len());
        for g in moving {
            let rest = elements((*g).into());
            assert!(!rest.is_empty(), "{g:?}: no elements read from its drawing");
            assert_ne!(still_form(*g), rest, "{g:?}: its still form is its resting picture");
            let count = elements(g.moving()).len();
            let parts: Vec<usize> = match g.motion() {
                Some(Motion::Travel { parts, .. } | Motion::Draw { parts } | Motion::Blink { parts } | Motion::Breathe { parts }) => parts.to_vec(),
                Some(Motion::Flow { part }) => vec![part],
                _ => Vec::new(),
            };
            assert!(parts.iter().all(|i| *i < count), "{g:?} moves a part its drawing lacks");
        }
    }

    #[test]
    fn drawings_read_as_lines_where_the_svg_puts_them() {
        use super::elements;
        // The push mark: its arrowhead, shaft and base line.
        let push = elements(Glyph::Push.into());
        assert_eq!(push.len(), 3);
        assert_eq!(push[2].lines, vec![vec![(5., 21.), (19., 21.)]]);
        assert_eq!(push[0].lines, vec![vec![(18., 9.), (12., 3.), (6., 9.)]]);
        // A circle, a rect with corners, and an arc land on the grid.
        let ring = &elements(Glyph::Idle.into())[0].lines[0];
        assert!(ring.iter().all(|(x, y)| (((x - 12.).powi(2) + (y - 12.).powi(2)).sqrt() - 10.).abs() < 0.01));
        let merge = &elements(Glyph::Merged.into())[2].lines[0];
        let end = merge.last().unwrap();
        assert!((end.0 - 15.).abs() < 0.01 && (end.1 - 18.).abs() < 0.01, "{end:?}");
        assert!(Glyph::ALL.iter().all(|g| !elements((*g).into()).is_empty()), "a picture read as nothing");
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

    /// The lines of an icon motion that set a beat without a `timing::` name: a raw period
    /// (`t / 1.3`) or a raw `Duration`.
    fn raw_beats(source: &str) -> Vec<String> {
        source
            .lines()
            .enumerate()
            .filter(|(_, line)| line.contains("(t / ") || line.contains("Duration::from_"))
            .filter(|(_, line)| !line.contains("timing::"))
            .map(|(n, line)| format!("{}: {}", n + 1, line.trim()))
            .collect()
    }

    /// Icon motions take their beat from the four names in `timing`, so they keep one rhythm, and
    /// a timed transformation anywhere else is one of the few listed here with its reason.
    #[test]
    fn icon_motions_take_their_beat_from_the_named_timings() {
        let charts = include_str!("charts.rs");
        let start = charts.find("pub fn moving(").expect("charts::moving");
        let end = charts.find("fn moved_by(").expect("charts::moved_by");
        let raw = raw_beats(&charts[start..end]);
        assert!(raw.is_empty(), "name the beat in glyph::timing:\n{}", raw.join("\n"));

        // Not icon motions: the Tasks bar's running part fades on its own slower beat, and a
        // working dot's ring leaves on the same one (`charts::PULSE`).
        let allowed =
            ["TimedTransformation::new(Duration::from_millis(2400))", "TimedTransformation::new(std::time::Duration::from_secs_f64(PULSE))"];
        let root = std::path::Path::new(env!("CARGO_MANIFEST_DIR")).join("src");
        let mut files = Vec::new();
        crate::theme::tests::sources(&root, &root, &mut files);
        let timed: Vec<String> = files
            .iter()
            .flat_map(|(name, source)| source.lines().map(move |line| (name, line.trim())))
            .filter(|(_, line)| {
                line.split("TimedTransformation::").skip(1).any(|after| after.trim_start_matches(char::is_alphanumeric).starts_with('('))
            })
            .filter(|(_, line)| !line.contains("timing::") && !allowed.iter().any(|a| line.contains(a)))
            .map(|(name, line)| format!("{name}: {line}"))
            .collect();
        assert!(timed.is_empty(), "a timed transformation takes a glyph::timing beat:\n{}", timed.join("\n"));
    }

    #[test]
    fn raw_beats_are_found() {
        assert_eq!(raw_beats("let a = (t / timing::FLOW).fract();\nlet b = (t / 1.3).fract();"), ["2: let b = (t / 1.3).fract();"]);
        assert_eq!(raw_beats("Duration::from_millis(900)"), ["1: Duration::from_millis(900)"]);
    }

    #[test]
    fn own_icon_paths_are_found() {
        assert_eq!(own_paths("svg().path(\"icons/x.svg\")\nicon(Glyph::Close, 13., c)"), ["1: svg().path(\"icons/x.svg\")"]);
    }
}
