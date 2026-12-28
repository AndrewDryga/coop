//! Mermaid flowcharts, state diagrams and sequence diagrams, drawn. Any other diagram, and one that uses more of
//! the language than is read here, stays the code it was written as.

use gpui::{Bounds, Div, FontWeight, Hsla, PathBuilder, Pixels, Point, Window, canvas, div, point, prelude::*, px};

use crate::theme::{self, LINE_BASE as LINE, Typeset as _};

const MOST_TEXT: usize = 16 * 1024;
const MOST_NODES: usize = 80;
const MOST_LINES: usize = 200;

/// The usual width of one letter, and the height of a line, in the size labels are drawn in.
const LETTER: f32 = 7.4;
const WRAP: usize = 30;

#[derive(Clone, Copy, Debug, PartialEq)]
enum Shape {
    Square,
    Round,
    Pill,
    Diamond,
    /// Where a state diagram starts, a filled dot, and where it ends, a dot in a ring.
    Start,
    End,
}

#[derive(Clone, Debug)]
struct Node {
    id: String,
    lines: Vec<String>,
    shape: Shape,
}

#[derive(Clone, Debug, PartialEq)]
struct Link {
    from: usize,
    to: usize,
    says: String,
    arrow: bool,
    back: bool,
    dotted: bool,
    thick: bool,
}

#[derive(Debug, Default)]
struct Flow {
    sideways: bool,
    flipped: bool,
    nodes: Vec<Node>,
    links: Vec<Link>,
}

/// Lines a label is drawn on: its own breaks, then no line much longer than `WRAP`.
fn wrapped(text: &str) -> Vec<String> {
    let text = text.trim().trim_matches('"').trim_matches('`').replace("<br/>", "\n").replace("<br>", "\n").replace("<br />", "\n").replace("\\n", "\n");
    let mut out = Vec::new();
    for line in text.lines() {
        let mut now = String::new();
        for word in line.split_whitespace() {
            if !now.is_empty() && now.chars().count() + word.chars().count() >= WRAP {
                out.push(std::mem::take(&mut now));
            }
            if !now.is_empty() {
                now.push(' ');
            }
            now.push_str(word);
        }
        out.push(now);
    }
    if out.is_empty() { vec![String::new()] } else { out }
}

fn width(line: &str) -> f32 {
    line.chars().map(|c| if c.is_ascii() { LETTER } else { LETTER * 1.7 }).sum()
}

fn widest(lines: &[String]) -> f32 {
    lines.iter().map(|l| width(l)).fold(0., f32::max)
}

/// The statements of a diagram, without its comments.
fn statements(text: &str) -> impl Iterator<Item = &str> {
    text.lines().map(str::trim).filter(|l| !l.is_empty() && !l.starts_with("%%"))
}

impl Flow {
    fn parse(text: &str) -> Option<Flow> {
        let mut lines = statements(text).flat_map(|l| l.split(';')).map(str::trim).filter(|l| !l.is_empty());
        let mut head = lines.next()?.split_whitespace();
        if !matches!(head.next()?, "graph" | "flowchart") {
            return None;
        }
        let mut flow = Flow::default();
        (flow.sideways, flow.flipped) = match head.next().unwrap_or("TD") {
            "TD" | "TB" => (false, false),
            "BT" => (false, true),
            "LR" => (true, false),
            "RL" => (true, true),
            _ => return None,
        };
        for line in lines {
            match line.split_whitespace().next()? {
                "classDef" | "class" | "style" | "linkStyle" | "click" => continue,
                "subgraph" | "end" | "direction" => return None,
                _ => flow.statement(line)?,
            }
            if flow.nodes.len() > MOST_NODES || flow.links.len() > MOST_LINES {
                return None;
            }
        }
        (!flow.nodes.is_empty()).then_some(flow)
    }

    fn statement(&mut self, line: &str) -> Option<()> {
        let mut rest = line;
        let mut from = self.group(&mut rest)?;
        while !rest.trim_start().is_empty() {
            let link = link(&mut rest)?;
            let to = self.group(&mut rest)?;
            for a in &from {
                for b in &to {
                    if a == b {
                        return None;
                    }
                    self.links.push(Link { from: *a, to: *b, ..link.clone() });
                }
            }
            from = to;
        }
        Some(())
    }

    /// One node, or several joined with `&`.
    fn group(&mut self, rest: &mut &str) -> Option<Vec<usize>> {
        let mut found = vec![self.node(rest)?];
        while let Some(more) = rest.trim_start().strip_prefix('&') {
            *rest = more;
            found.push(self.node(rest)?);
        }
        Some(found)
    }

    fn node(&mut self, rest: &mut &str) -> Option<usize> {
        let text = rest.trim_start();
        let mut end = 0;
        for (i, c) in text.char_indices() {
            // A dash belongs to the name only between two letters: `my-node`, never `A-->B`.
            let joins = c == '-' && i > 0 && text[i + 1..].starts_with(|n: char| n.is_alphanumeric());
            if !(c.is_alphanumeric() || c == '_' || joins) {
                break;
            }
            end = i + c.len_utf8();
        }
        if end == 0 {
            return None;
        }
        let (id, mut text) = text.split_at(end);
        const SHAPES: [(&str, &str, Shape); 12] = [
            ("(((", ")))", Shape::Pill),
            ("((", "))", Shape::Pill),
            ("([", "])", Shape::Pill),
            ("[(", ")]", Shape::Round),
            ("[[", "]]", Shape::Square),
            ("[/", "/]", Shape::Square),
            ("[\\", "\\]", Shape::Square),
            ("{{", "}}", Shape::Pill),
            ("[", "]", Shape::Square),
            ("(", ")", Shape::Round),
            ("{", "}", Shape::Diamond),
            (">", "]", Shape::Square),
        ];
        let mut drawn = None;
        if let Some((open, close, shape)) = SHAPES.into_iter().find(|(open, ..)| text.starts_with(open)) {
            let inner = &text[open.len()..];
            // A quoted label can hold the closing bracket.
            let from = if inner.starts_with('"') { inner[1..].find('"')? + 2 } else { 0 };
            let at = from + inner[from..].find(close)?;
            drawn = Some((wrapped(&inner[..at]), shape));
            text = &inner[at + close.len()..];
        }
        if let Some(class) = text.strip_prefix(":::") {
            text = class.trim_start_matches(|c: char| c.is_alphanumeric() || c == '_' || c == '-');
        }
        *rest = text;
        let at = match self.nodes.iter().position(|n| n.id == id) {
            Some(at) => at,
            None => {
                self.nodes.push(Node { id: id.into(), lines: vec![id.into()], shape: Shape::Square });
                self.nodes.len() - 1
            }
        };
        if let Some((lines, shape)) = drawn {
            (self.nodes[at].lines, self.nodes[at].shape) = (lines, shape);
        }
        Some(at)
    }
}

/// A state diagram as the flowchart it is: states in rounded boxes, a transition as an arrow with
/// its event. One with states inside a state, notes, forks or parallel parts stays code.
fn states(text: &str) -> Option<Flow> {
    let mut lines = statements(text);
    if !matches!(lines.next()?, "stateDiagram" | "stateDiagram-v2") {
        return None;
    }
    let mut flow = Flow::default();
    // A state by its name, and the two marks `[*]` stands for by where it is written.
    fn state(flow: &mut Flow, name: &str, from: bool) -> Option<usize> {
        let name = name.split(":::").next()?.trim();
        let (id, shape) = match (name, from) {
            ("[*]", true) => ("[*] start", Shape::Start),
            ("[*]", false) => ("[*] end", Shape::End),
            _ if name.starts_with(char::is_alphanumeric) && name.chars().all(|c| c.is_alphanumeric() || c == '_' || c == '-') => (name, Shape::Round),
            _ => return None,
        };
        Some(flow.nodes.iter().position(|n| n.id == id).unwrap_or_else(|| {
            let lines = if shape == Shape::Round { vec![id.to_string()] } else { Vec::new() };
            flow.nodes.push(Node { id: id.into(), lines, shape });
            flow.nodes.len() - 1
        }))
    }
    for line in lines {
        let first = line.split_whitespace().next()?;
        if matches!(first, "classDef" | "class" | "hide") {
            continue;
        }
        if first == "direction" {
            (flow.sideways, flow.flipped) = match line.split_whitespace().nth(1)? {
                "TB" | "TD" => (false, false),
                "BT" => (false, true),
                "LR" => (true, false),
                "RL" => (true, true),
                _ => return None,
            };
        } else if let Some((from, rest)) = line.split_once("-->") {
            let (to, says) = rest.split_once(':').unwrap_or((rest, ""));
            let (a, b) = (state(&mut flow, from, true)?, state(&mut flow, to, false)?);
            let says = wrapped(says).join(" ");
            if a == b {
                // A state that leads to itself says so on a line of its own: no arrow turns back.
                flow.nodes[a].lines.push(format!("↻ {says}").trim_end().to_string());
            } else {
                flow.links.push(Link { from: a, to: b, says, arrow: true, back: false, dotted: false, thick: false });
            }
        } else if first == "state" {
            // `state "Words" as name`, and a choice, drawn as the diamond a flowchart has.
            let rest = line["state".len()..].trim();
            if let Some(rest) = rest.strip_prefix('"') {
                // text: Mermaid's own syntax, `state "Words" as name`
                let (words, name) = rest.split_once("\" as ")?;
                let at = state(&mut flow, name, true)?;
                flow.nodes[at].lines = wrapped(words);
            } else if let Some(name) = rest.strip_suffix("<<choice>>") {
                let at = state(&mut flow, name, true)?;
                (flow.nodes[at].lines, flow.nodes[at].shape) = (vec![String::new()], Shape::Diamond);
            } else {
                return None;
            }
        } else if let Some((name, words)) = line.split_once(':') {
            // `name : words` is what the state's box says.
            let at = state(&mut flow, name, true)?;
            flow.nodes[at].lines = wrapped(words);
        } else {
            // A bare name is a state with nothing leading to it yet; anything else is not read.
            state(&mut flow, line, true).filter(|at| flow.nodes[*at].shape == Shape::Round)?;
        }
        if flow.nodes.len() > MOST_NODES || flow.links.len() > MOST_LINES {
            return None;
        }
    }
    (!flow.links.is_empty()).then_some(flow)
}

/// The arrow between two nodes, with its label.
fn link(rest: &mut &str) -> Option<Link> {
    let text = rest.trim_start();
    let back = text.starts_with('<');
    let text = text.strip_prefix('<').unwrap_or(text);
    let run = |t: &str| t.len() - t.trim_start_matches(['-', '=', '.']).len();
    let mut n = run(text);
    let mark = &text[..n];
    if n < 2 {
        return None;
    }
    let (dotted, thick) = (mark.contains('.'), mark.contains('='));
    let mut says = String::new();
    let mut after = &text[n..];
    let ends = |t: &str| t.starts_with('>') || (t.starts_with(['x', 'o']) && t[1..].starts_with([' ', '|']));
    if n == 2 && !ends(after) {
        // `-- label -->`: the label runs to the next part of the arrow.
        let close = if thick { "==" } else if dotted { ".-" } else { "--" };
        let at = after.find(close)?;
        says = after[..at].into();
        after = &after[at..];
        n = run(after);
        after = &after[n..];
    }
    let arrow = ends(after);
    if arrow {
        after = &after[1..];
    }
    if let Some(label) = after.trim_start().strip_prefix('|') {
        let at = label.find('|')?;
        says = label[..at].into();
        after = &label[at + 1..];
    }
    *rest = after;
    Some(Link { from: 0, to: 0, says: wrapped(&says).join(" "), arrow, back, dotted, thick })
}

/// Where everything of a flowchart is drawn.
struct Placed {
    size: (f32, f32),
    /// The middle and the size of each node.
    nodes: Vec<(f32, f32, f32, f32)>,
    /// The points each link goes through, in its own direction.
    links: Vec<Vec<(f32, f32)>>,
}

impl Node {
    fn size(&self) -> (f32, f32) {
        let (w, h) = (widest(&self.lines) + 28., self.lines.len() as f32 * LINE + 18.);
        match self.shape {
            Shape::Diamond => (w * 1.3 + 16., h * 1.5 + 8.),
            Shape::Pill => (w + 12., h),
            Shape::Start | Shape::End => (16., 16.),
            _ => (w.max(48.), h),
        }
    }
}

impl Flow {
    /// Rows from the first node to the last, each node under the ones that lead to it.
    fn place(&self) -> Placed {
        let n = self.nodes.len();
        let mut out = vec![Vec::new(); n];
        for (i, l) in self.links.iter().enumerate() {
            out[l.from].push((i, l.to));
        }
        // A link that closes a circle is laid out the other way round.
        let mut turned = vec![false; self.links.len()];
        let mut state = vec![0u8; n];
        for start in 0..n {
            let mut stack = vec![(start, 0usize)];
            if state[start] != 0 {
                continue;
            }
            state[start] = 1;
            while let Some((at, next)) = stack.pop() {
                let Some(&(i, to)) = out[at].get(next) else {
                    state[at] = 2;
                    continue;
                };
                stack.push((at, next + 1));
                match state[to] {
                    0 => {
                        state[to] = 1;
                        stack.push((to, 0));
                    }
                    1 => turned[i] = true,
                    _ => {}
                }
            }
        }
        let ends: Vec<(usize, usize)> = self.links.iter().zip(&turned).map(|(l, turned)| if *turned { (l.to, l.from) } else { (l.from, l.to) }).collect();
        let mut rank = vec![0usize; n];
        for _ in 0..n {
            let mut moved = false;
            for &(a, b) in &ends {
                if rank[b] < rank[a] + 1 {
                    rank[b] = rank[a] + 1;
                    moved = true;
                }
            }
            if !moved {
                break;
            }
        }
        // Every spot of a row: the nodes, then one for each link that passes through.
        let along = |(w, h): (f32, f32)| if self.sideways { (w, h) } else { (h, w) };
        let mut spots: Vec<(usize, f32, f32)> = (0..n).map(|i| (rank[i], along(self.nodes[i].size()).0, along(self.nodes[i].size()).1)).collect();
        let mut chains: Vec<Vec<usize>> = Vec::new();
        for (&(a, b), l) in ends.iter().zip(&self.links) {
            let mut chain = vec![a];
            for r in rank[a] + 1..rank[b] {
                spots.push((r, 0., if self.sideways { LINE } else { width(&l.says).max(10.) }));
                chain.push(spots.len() - 1);
            }
            chain.push(b);
            chains.push(chain);
        }
        let rows = spots.iter().map(|s| s.0).max().unwrap_or(0) + 1;
        let mut row: Vec<Vec<usize>> = vec![Vec::new(); rows];
        spots.iter().enumerate().for_each(|(i, s)| row[s.0].push(i));
        let mut near: Vec<Vec<usize>> = vec![Vec::new(); spots.len()];
        for pair in chains.iter().flat_map(|c| c.windows(2)) {
            near[pair[0]].push(pair[1]);
            near[pair[1]].push(pair[0]);
        }
        const GAP: f32 = 28.;
        let mut at = vec![0f32; spots.len()];
        for r in &row {
            let mut x = 0.;
            for &i in r {
                at[i] = x + spots[i].2 / 2.;
                x += spots[i].2 + GAP;
            }
        }
        for pass in 0..12 {
            let order: Vec<usize> = if pass % 2 == 0 { (0..rows).collect() } else { (0..rows).rev().collect() };
            for r in order {
                let wants = |i: usize| {
                    // The first passes look one way, so the order settles; the last look both ways.
                    let seen = near[i].iter().filter(|&&j| pass >= 8 || (spots[j].0 < r) == (pass % 2 == 0));
                    let (sum, count) = seen.fold((0., 0), |(s, c), &j| (s + at[j], c + 1));
                    if count == 0 { at[i] } else { sum / count as f32 }
                };
                let mut wanted: Vec<(usize, f32)> = row[r].iter().map(|&i| (i, wants(i))).collect();
                if pass < 8 {
                    wanted.sort_by(|a, b| a.1.total_cmp(&b.1));
                }
                let mut end = f32::MIN;
                let mut shift = 0.;
                for &(i, want) in &wanted {
                    at[i] = want.max(end + spots[i].2 / 2.);
                    end = at[i] + spots[i].2 / 2. + GAP;
                    shift += want - at[i];
                }
                let shift = shift / wanted.len().max(1) as f32;
                wanted.iter().for_each(|&(i, _)| at[i] += shift);
                row[r] = wanted.into_iter().map(|(i, _)| i).collect();
            }
        }
        let low = (0..spots.len()).map(|i| at[i] - spots[i].2 / 2.).fold(f32::MAX, f32::min);
        at.iter_mut().for_each(|x| *x -= low);
        let across = (0..spots.len()).map(|i| at[i] + spots[i].2 / 2.).fold(0., f32::max);
        // The rows, with room between two of them for the words on their links.
        let mut top = vec![0f32; rows];
        let mut deep = 0.;
        for r in 0..rows {
            let tall = row[r].iter().map(|&i| spots[i].1).fold(0., f32::max);
            top[r] = deep + tall / 2.;
            let words = ends.iter().zip(&self.links).filter(|((a, _), l)| rank[*a] == r && !l.says.is_empty()).map(|(_, l)| width(&l.says)).fold(0., f32::max);
            deep += tall + if self.sideways { 40. + words } else if words > 0. { 58. } else { 40. };
            if r + 1 == rows {
                deep = top[r] + tall / 2.;
            }
        }
        let point = |along: f32, across: f32| {
            let along = if self.flipped { deep - along } else { along };
            if self.sideways { (along, across) } else { (across, along) }
        };
        let nodes = (0..n)
            .map(|i| {
                let (x, y) = point(top[rank[i]], at[i]);
                let (w, h) = self.nodes[i].size();
                (x, y, w, h)
            })
            .collect();
        let mut pairs: Vec<(usize, usize)> = Vec::new();
        let links = chains
            .iter()
            .enumerate()
            .map(|(k, chain)| {
                let (a, b) = (chain[0], chain[chain.len() - 1]);
                // Two links between the same two nodes run side by side.
                let twins = pairs.iter().filter(|p| **p == (a, b)).count() as f32;
                pairs.push((a, b));
                let aside = twins * 14.;
                let last = chain.len() - 1;
                let mut points: Vec<(f32, f32)> = chain
                    .iter()
                    .enumerate()
                    .map(|(p, &i)| {
                        let edge = if p == 0 { spots[i].1 / 2. } else if p == last { -spots[i].1 / 2. } else { 0. };
                        point(top[spots[i].0] + edge, at[i] + aside)
                    })
                    .collect();
                if turned[k] {
                    points.reverse();
                }
                points
            })
            .collect();
        let size = if self.sideways { (deep, across) } else { (across, deep) };
        Placed { size, nodes, links }
    }
}

#[derive(Debug, PartialEq)]
enum Step {
    Message { from: usize, to: usize, says: Vec<String>, dotted: bool, arrow: bool, lost: bool },
    Note { from: usize, to: usize, beside: i8, says: Vec<String> },
    Open(String),
    Else(String),
    Close,
}

#[derive(Debug, Default)]
struct Sequence {
    who: Vec<(String, String)>,
    steps: Vec<Step>,
}

impl Sequence {
    fn parse(text: &str) -> Option<Sequence> {
        let mut lines = statements(text);
        if lines.next()? != "sequenceDiagram" {
            return None;
        }
        let mut s = Sequence::default();
        let mut open = 0;
        for line in lines {
            let line = line.trim_end_matches(';');
            let (word, rest) = line.split_once(char::is_whitespace).map(|(w, r)| (w, r.trim())).unwrap_or((line, ""));
            match word {
                "participant" | "actor" => {
                    let (id, name) = rest.split_once(" as ").unwrap_or((rest, rest));
                    let at = s.of(id)?;
                    s.who[at].1 = wrapped(name).join(" ");
                }
                "autonumber" | "activate" | "deactivate" | "title" => {}
                "box" | "create" | "destroy" | "links" | "link" => return None,
                "Note" | "note" => {
                    let (place, says) = rest.split_once(':')?;
                    let (beside, of) = if let Some(of) = place.strip_prefix("over ") {
                        (0, of)
                    } else if let Some(of) = place.strip_prefix("left of ") {
                        (-1, of)
                    } else {
                        (1, place.strip_prefix("right of ")?)
                    };
                    let mut of = of.split(',');
                    let from = s.of(of.next()?)?;
                    let to = match of.next() {
                        Some(to) => s.of(to)?,
                        None => from,
                    };
                    s.steps.push(Step::Note { from: from.min(to), to: from.max(to), beside, says: wrapped(says) });
                }
                "loop" | "alt" | "opt" | "par" | "critical" | "break" => {
                    open += 1;
                    s.steps.push(Step::Open(format!("{word} {rest}").trim().into()));
                }
                "rect" => {
                    open += 1;
                    s.steps.push(Step::Open(String::new()));
                }
                "else" | "and" | "option" if open > 0 => s.steps.push(Step::Else(rest.into())),
                "end" if open > 0 => {
                    open -= 1;
                    s.steps.push(Step::Close);
                }
                _ => s.message(line)?,
            }
            if s.who.len() > 16 || s.steps.len() > MOST_LINES {
                return None;
            }
        }
        (open == 0 && !s.steps.is_empty()).then_some(s)
    }

    /// The place of a participant, which its first use adds.
    fn of(&mut self, id: &str) -> Option<usize> {
        let id = id.trim();
        if id.is_empty() {
            return None;
        }
        Some(self.who.iter().position(|w| w.0 == id).unwrap_or_else(|| {
            self.who.push((id.into(), id.into()));
            self.who.len() - 1
        }))
    }

    fn message(&mut self, line: &str) -> Option<()> {
        let (way, says) = line.split_once(':').unwrap_or((line, ""));
        const ARROWS: [&str; 8] = ["-->>", "->>", "--x", "--)", "-->", "-x", "-)", "->"];
        let (at, arrow) = ARROWS.iter().filter_map(|a| way.find(a).map(|at| (at, *a))).min_by_key(|(at, a)| (*at, std::cmp::Reverse(a.len())))?;
        if way[..at].ends_with('<') {
            return None;
        }
        let from = self.of(&way[..at])?;
        let to = self.of(way[at + arrow.len()..].trim().trim_start_matches(['+', '-']))?;
        self.steps.push(Step::Message { from, to, says: wrapped(says), dotted: arrow.starts_with("--"), arrow: !matches!(arrow, "->" | "-->"), lost: arrow.ends_with('x') });
        Some(())
    }
}

type Stroke = (Vec<(f32, f32)>, bool, f32, Hsla);

/// What is painted under the words: lines, arrow heads and filled shapes.
#[derive(Default)]
struct Ink {
    strokes: Vec<Stroke>,
    curves: Vec<(Vec<(f32, f32)>, bool, bool, f32)>,
    fills: Vec<(Vec<(f32, f32)>, Hsla)>,
}

fn ink() -> Hsla {
    theme::muted()
}

impl Ink {
    fn line(&mut self, a: (f32, f32), b: (f32, f32), dotted: bool, color: Hsla) {
        self.strokes.push((vec![a, b], dotted, 1.2, color));
    }

    /// An arrow head at `tip` for a line that comes from `from`.
    fn head(&mut self, from: (f32, f32), tip: (f32, f32)) {
        let (dx, dy) = (tip.0 - from.0, tip.1 - from.1);
        let long = (dx * dx + dy * dy).sqrt().max(0.01);
        let (ux, uy) = (dx / long, dy / long);
        let base = (tip.0 - ux * 8., tip.1 - uy * 8.);
        self.fills.push((vec![tip, (base.0 - uy * 4., base.1 + ux * 4.), (base.0 + uy * 4., base.1 - ux * 4.)], ink()));
    }

    fn paint(&self, bounds: Bounds<Pixels>, window: &mut Window) {
        let at = |p: (f32, f32)| -> Point<Pixels> { point(bounds.origin.x + px(p.0), bounds.origin.y + px(p.1)) };
        let pen = |dotted: bool, width: f32| {
            let b = PathBuilder::stroke(px(width));
            if dotted { b.dash_array(&[px(4.), px(4.)]) } else { b }
        };
        for (points, dotted, width, color) in &self.strokes {
            let mut b = pen(*dotted, *width);
            b.move_to(at(points[0]));
            points[1..].iter().for_each(|p| b.line_to(at(*p)));
            if let Ok(path) = b.build() {
                window.paint_path(path, *color);
            }
        }
        for (points, sideways, dotted, width) in &self.curves {
            let mut b = pen(*dotted, *width);
            b.move_to(at(points[0]));
            for pair in points.windows(2) {
                let (p, q) = (pair[0], pair[1]);
                let (one, two) = match sideways {
                    true => (((p.0 + q.0) / 2., p.1), ((p.0 + q.0) / 2., q.1)),
                    false => ((p.0, (p.1 + q.1) / 2.), (q.0, (p.1 + q.1) / 2.)),
                };
                b.cubic_bezier_to(at(q), at(one), at(two));
            }
            if let Ok(path) = b.build() {
                window.paint_path(path, ink());
            }
        }
        for (points, color) in &self.fills {
            let mut b = PathBuilder::fill();
            b.move_to(at(points[0]));
            points[1..].iter().for_each(|p| b.line_to(at(*p)));
            b.close();
            if let Ok(path) = b.build() {
                window.paint_path(path, *color);
            }
        }
    }
}

/// Lines of words around a middle point.
fn words(lines: &[String], x: f32, y: f32, w: f32, h: f32) -> Div {
    div()
        .absolute()
        .left(px(x - w / 2.))
        .top(px(y - h / 2.))
        .w(px(w))
        .h(px(h))
        .flex()
        .flex_col()
        .items_center()
        .justify_center()
        .type_sm()
        .line_height(px(theme::LINE_BASE)) // looser: one label line over the next
        .whitespace_nowrap()
        .text_color(theme::text())
        .children(lines.iter().map(|l| div().child(l.clone())))
}

fn sheet_of((w, h): (f32, f32), ink: Ink, over: Vec<Div>) -> Div {
    div()
        .relative()
        .flex_none()
        .font_family(theme::SANS)
        .w(px(w))
        .h(px(h))
        .child(canvas(|_, _, _| {}, move |bounds, _, window, _| ink.paint(bounds, window)).absolute().size_full())
        .children(over)
}

fn draw_flow(flow: &Flow) -> Div {
    let placed = flow.place();
    let (mut ink_, mut over) = (Ink::default(), Vec::new());
    for (link, points) in flow.links.iter().zip(&placed.links) {
        ink_.curves.push((points.clone(), flow.sideways, link.dotted, if link.thick { 2.4 } else { 1.2 }));
        let n = points.len();
        // A curve ends along the way the rows run.
        let before = |tip: (f32, f32), from: (f32, f32)| if flow.sideways { (from.0, tip.1) } else { (tip.0, from.1) };
        if link.arrow {
            ink_.head(before(points[n - 1], points[n - 2]), points[n - 1]);
        }
        if link.back {
            ink_.head(before(points[0], points[1]), points[0]);
        }
        if !link.says.is_empty() {
            // A long link has room of its own where it passes a row; a short one, between its rows.
            let (x, y) = match n {
                2 => ((points[0].0 + points[1].0) / 2., (points[0].1 + points[1].1) / 2.),
                _ => points[n / 2],
            };
            let label = words(std::slice::from_ref(&link.says), x, y, width(&link.says) + 10., LINE);
            over.push(label.rounded(px(theme::RADIUS_4)).bg(theme::inset()).text_color(theme::muted()));
        }
    }
    for (node, &(x, y, w, h)) in flow.nodes.iter().zip(&placed.nodes) {
        let label = words(&node.lines, x, y, w, h);
        if matches!(node.shape, Shape::Start | Shape::End) {
            let dot = |size: f32| div().absolute().left(px(x - size / 2.)).top(px(y - size / 2.)).size(px(size)).rounded_full();
            over.push(match node.shape {
                Shape::Start => dot(12.).bg(ink()),
                _ => dot(16.).border_1().border_color(ink()),
            });
            if node.shape == Shape::End {
                over.push(dot(8.).bg(ink()));
            }
        } else if node.shape == Shape::Diamond {
            let corners = vec![(x, y - h / 2.), (x + w / 2., y), (x, y + h / 2.), (x - w / 2., y)];
            let mut edge = corners.clone();
            edge.push(corners[0]);
            ink_.fills.push((corners, theme::raised()));
            ink_.strokes.push((edge, false, 1., ink()));
            over.push(label);
        } else {
            let round = match node.shape {
                Shape::Pill => h / 2.,
                Shape::Round => theme::RADIUS_10,
                _ => theme::RADIUS_4,
            };
            over.push(label.rounded(px(round)).bg(theme::raised()).border_1().border_color(theme::border_float()));
        }
    }
    // The diamonds' lines are painted after their fills.
    sheet_of((placed.size.0 + 2., placed.size.1 + 2.), ink_, over)
}

fn draw_sequence(s: &Sequence) -> Div {
    const HEAD: f32 = 34.;
    let n = s.who.len();
    let half: Vec<f32> = s.who.iter().map(|w| (width(&w.1) + 28.).max(72.) / 2.).collect();
    // The room between two neighbours: their heads, and the words of what goes between them.
    let mut gaps: Vec<f32> = (0..n.saturating_sub(1)).map(|i| half[i] + half[i + 1] + 28.).collect();
    let (mut left, mut right) = (half.first().copied().unwrap_or(0.), half.last().copied().unwrap_or(0.));
    for step in &s.steps {
        let (a, b, w) = match step {
            Step::Message { from, to, says, .. } if from == to => (*from, from + 1, widest(says) + 60.),
            Step::Message { from, to, says, .. } => (*from.min(to), *from.max(to), widest(says) + 32.),
            Step::Note { from, to, beside: 0, says } if from == to => {
                let half = (widest(says) + 24.) / 2.;
                if *from == 0 { left = left.max(half) }
                if from + 1 == n { right = right.max(half) }
                continue;
            }
            Step::Note { from, to, beside: 0, says } => (*from, *to, widest(says) + 24.),
            Step::Note { from, beside: -1, says, .. } if *from == 0 => {
                left = left.max(widest(says) + 44.);
                continue;
            }
            Step::Note { from, beside: -1, says, .. } => (from - 1, *from, widest(says) + 56.),
            Step::Note { from, says, .. } => (*from, from + 1, widest(says) + 56.),
            _ => continue,
        };
        if b >= n {
            right = right.max(w);
            continue;
        }
        let have: f32 = gaps[a..b].iter().sum();
        if have < w {
            let more = (w - have) / (b - a) as f32;
            gaps[a..b].iter_mut().for_each(|g| *g += more);
        }
    }
    // Frames inside frames each take a little more room at the sides.
    let edge = 24.;
    let mut x = vec![left + edge];
    gaps.iter().for_each(|g| x.push(x[x.len() - 1] + g));
    let wide = x[n - 1] + right + edge;
    let (mut ink_, mut over, mut open) = (Ink::default(), Vec::new(), Vec::new());
    let mut y = HEAD + 14.;
    for step in &s.steps {
        match step {
            Step::Message { from, to, says, dotted, arrow, lost } => {
                let tall = if says.iter().all(String::is_empty) { 0. } else { says.len() as f32 * LINE };
                let (a, b) = (x[*from], x[*to]);
                let line = y + tall + 4.;
                if from == to {
                    let points = vec![(a, line), (a + 34., line), (a + 34., line + 18.), (a, line + 18.)];
                    ink_.head(points[2], points[3]);
                    ink_.strokes.push((points, *dotted, 1.2, ink()));
                    over.push(words(says, a + widest(says) / 2. + 12., y + tall / 2., widest(says) + 8., tall));
                    y = line + 34.;
                    continue;
                }
                ink_.line((a, line), (b, line), *dotted, ink());
                if *lost {
                    ink_.line((b - 5., line - 5.), (b + 5., line + 5.), false, ink());
                    ink_.line((b - 5., line + 5.), (b + 5., line - 5.), false, ink());
                } else if *arrow {
                    ink_.head((a, line), (b, line));
                }
                over.push(words(says, (a + b) / 2., y + tall / 2., widest(says) + 8., tall).bg(theme::inset()));
                y = line + 16.;
            }
            Step::Note { from, to, beside, says } => {
                let (w, h) = (widest(says) + 24., says.len() as f32 * LINE + 10.);
                let (middle, w) = match beside {
                    0 => ((x[*from] + x[*to]) / 2., w.max(x[*to] - x[*from] + 24.)),
                    -1 => (x[*from] - w / 2. - 12., w),
                    _ => (x[*from] + w / 2. + 12., w),
                };
                over.push(words(says, middle, y + h / 2., w, h).rounded(px(theme::RADIUS_4)).bg(theme::tint_chip(theme::cyan())));
                y += h + 14.;
            }
            Step::Open(says) => {
                over.push(caption(says, open.len(), y));
                open.push(y);
                y += if says.is_empty() { 12. } else { LINE + 14. };
            }
            Step::Else(says) => {
                let side = open.len().saturating_sub(1) as f32 * 6. + 2.;
                ink_.line((side, y), (wide - side, y), true, theme::border_float());
                over.push(caption(says, open.len().saturating_sub(1), y));
                y += LINE + 14.;
            }
            Step::Close => {
                let top = open.pop().unwrap_or(y);
                let side = open.len() as f32 * 6. + 2.;
                over.insert(0, div().absolute().left(px(side)).top(px(top)).w(px(wide - side * 2.)).h(px(y - top)).rounded(px(theme::RADIUS_6)).border_1().border_color(theme::border_float()));
                y += 12.;
            }
        }
    }
    for (i, (_, name)) in s.who.iter().enumerate() {
        ink_.strokes.insert(0, (vec![(x[i], HEAD), (x[i], y)], true, 1., theme::border_float()));
        let head = words(std::slice::from_ref(name), x[i], HEAD / 2., half[i] * 2., HEAD);
        over.push(head.font_weight(FontWeight::MEDIUM).rounded(px(theme::RADIUS_6)).bg(theme::raised()).border_1().border_color(theme::border_float()));
    }
    sheet_of((wide, y + 2.), ink_, over)
}

fn caption(says: &str, depth: usize, y: f32) -> Div {
    div().absolute().left(px(depth as f32 * 6. + 10.)).top(px(y + 4.)).type_xs().whitespace_nowrap().text_color(theme::muted()).child(says.to_string())
}

/// A Mermaid diagram as a drawing, when it is one this app can draw.
pub fn draw(text: &str) -> Option<Div> {
    if text.len() > MOST_TEXT {
        return None;
    }
    Flow::parse(text).or_else(|| states(text)).map(|f| draw_flow(&f)).or_else(|| Sequence::parse(text).map(|s| draw_sequence(&s)))
}

#[cfg(test)]
mod tests {
    use super::*;

    fn flow(text: &str) -> Flow {
        Flow::parse(text).unwrap_or_else(|| panic!("not read: {text}"))
    }

    #[test]
    fn a_flowchart_is_read() {
        let f = flow("flowchart LR\n  %% a note\n  A[\"Start (now)\"] --> B{Is it ok?}\n  B -->|yes| C([Done]); B -- no --> my-node\n  C -.-> D & E\n  D <==> E\n  style A fill:#fff");
        assert!(f.sideways && !f.flipped);
        let names: Vec<&str> = f.nodes.iter().map(|n| n.id.as_str()).collect();
        assert_eq!(names, ["A", "B", "C", "my-node", "D", "E"]);
        assert_eq!((f.nodes[0].lines.join(" "), f.nodes[1].shape, f.nodes[2].shape), ("Start (now)".into(), Shape::Diamond, Shape::Pill));
        let links: Vec<(usize, usize, &str)> = f.links.iter().map(|l| (l.from, l.to, l.says.as_str())).collect();
        assert_eq!(links, [(0, 1, ""), (1, 2, "yes"), (1, 3, "no"), (2, 4, ""), (2, 5, ""), (4, 5, "")]);
        assert!(f.links[3].dotted && f.links[5].thick && f.links[5].back && f.links.iter().all(|l| l.arrow));
        assert!(!flow("graph TD\nA --- B").links[0].arrow);
    }

    #[test]
    fn what_is_not_read_whole_stays_code() {
        for text in ["", "pie\n\"a\": 1", "graph TD\nsubgraph x\nA-->B\nend", "graph TD\nA ~~~ B", "graph TD\nA[open --> B", "graph TD\nA --> A", "sequenceDiagram", "sequenceDiagram\nA->>B: x\nend", "sequenceDiagram\nloop x\nA->>B: x"] {
            assert!(draw(text).is_none(), "{text}");
        }
        assert!(draw(&format!("graph TD\n{}", "A-->B\n".repeat(4000))).is_none());
    }

    #[test]
    fn nodes_never_cover_each_other() {
        for text in ["graph TD\nA-->B\nA-->C\nA-->D\nB-->E\nC-->E\nD-->E\nE-->A\nA-->E", "graph LR\nA-->B-->C-->A\nD-->C\nD-->B\nX-->Y", "graph BT\nA & B & C --> D & E & F"] {
            let f = flow(text);
            let placed = f.place();
            for (i, a) in placed.nodes.iter().enumerate() {
                assert!(a.0 - a.2 / 2. >= -0.5 && a.0 + a.2 / 2. <= placed.size.0 + 0.5, "{text}: {a:?} in {:?}", placed.size);
                assert!(a.1 - a.3 / 2. >= -0.5 && a.1 + a.3 / 2. <= placed.size.1 + 0.5, "{text}: {a:?} in {:?}", placed.size);
                for b in &placed.nodes[i + 1..] {
                    let apart = (a.0 - b.0).abs() >= (a.2 + b.2) / 2. || (a.1 - b.1).abs() >= (a.3 + b.3) / 2.;
                    assert!(apart, "{text}: {a:?} and {b:?}");
                }
            }
            for (l, points) in f.links.iter().zip(&placed.links) {
                let (from, end) = (placed.nodes[l.from], points[0]);
                assert!((from.0 - end.0).abs() <= from.2 / 2. + 15. && (from.1 - end.1).abs() <= from.3 / 2. + 15., "{text}: a link starts at its node");
            }
        }
    }

    #[test]
    fn a_state_diagram_is_read_as_a_flowchart() {
        let f = states("stateDiagram-v2\n  direction LR\n  %% the task's life\n  [*] --> Todo\n  Todo --> InProgress: claim\n  state \"Waits for an answer\" as Blocked\n  InProgress --> Blocked : block\n  Blocked --> Todo: unblock\n  InProgress --> InProgress: retry\n  InProgress --> Done\n  Done --> [*]").expect("read");
        assert!(f.sideways);
        let names: Vec<(&str, Shape)> = f.nodes.iter().map(|n| (n.id.as_str(), n.shape)).collect();
        assert_eq!(names, [("[*] start", Shape::Start), ("Todo", Shape::Round), ("InProgress", Shape::Round), ("Blocked", Shape::Round), ("Done", Shape::Round), ("[*] end", Shape::End)]);
        assert_eq!(f.nodes[3].lines, ["Waits for an answer"]);
        // A state that leads to itself keeps the event in its box.
        assert_eq!(f.nodes[2].lines, ["InProgress", "↻ retry"]);
        let links: Vec<(usize, usize, &str)> = f.links.iter().map(|l| (l.from, l.to, l.says.as_str())).collect();
        assert_eq!(links, [(0, 1, ""), (1, 2, "claim"), (2, 3, "block"), (3, 1, "unblock"), (2, 4, ""), (4, 5, "")]);
        assert!(draw("stateDiagram\nA --> B").is_some());
        // What is not read whole stays the code it was written as.
        for text in ["stateDiagram-v2", "stateDiagram-v2\nstate A {\n  B --> C\n}", "stateDiagram-v2\nA --> B\nnote right of A: why", "stateDiagram-v2\nstate f <<fork>>\nA --> f", "stateDiagram-v2\nA --> B\n--\nC --> D", "stateDiagram-v2\nMy state --> B"] {
            assert!(draw(text).is_none(), "{text}");
        }
    }

    #[test]
    fn a_sequence_is_read() {
        let s = Sequence::parse("sequenceDiagram\n  autonumber\n  participant A as Agent\n  A->>+B: Ask: now\n  B-->>-A: Answer\n  Note over A,B: Both\n  alt ok\n  A-)C: Go\n  else not\n  A-xC: Stop\n  end").unwrap();
        assert_eq!(s.who.iter().map(|w| w.1.as_str()).collect::<Vec<_>>(), ["Agent", "B", "C"]);
        assert_eq!(s.steps[0], Step::Message { from: 0, to: 1, says: vec!["Ask: now".into()], dotted: false, arrow: true, lost: false });
        assert!(matches!(&s.steps[1], Step::Message { from: 1, to: 0, dotted: true, .. }));
        assert_eq!(s.steps[3], Step::Open("alt ok".into()));
        assert!(matches!(&s.steps[6], Step::Message { lost: true, .. }) && s.steps[7] == Step::Close);
    }
}
