//! Markdown as blocks to draw: writing with its marks taken out and kept as spans, headings,
//! code, tables, quotes, check lists and rules. One parser for agent replies and task files.

pub mod math;

use std::ops::Range;
use std::path::Path;

/// A Markdown code fence longer than any run of backticks in the text.
pub fn code_fence(text: &str) -> String {
    if !text.contains('`') {
        return "```".to_string();
    }
    let longest = text.as_bytes().split(|&b| b != b'`').map(<[u8]>::len).max().unwrap_or(0);
    "`".repeat((longest + 1).max(3))
}

pub const BOLD: u16 = 1;
pub const MONO: u16 = 2;
pub const ITALIC: u16 = 4;
pub const STRIKE: u16 = 8;
pub const LINK: u16 = 16;
pub const ADDED: u16 = 32;
pub const REMOVED: u16 = 64;
pub const DIM: u16 = 128;
/// A file named inside a message, drawn as a small tag.
pub const CHIP: u16 = 256;
/// Letters that take their room but are not drawn: a tag's brackets, which read as its padding.
pub const UNSEEN: u16 = 512;
/// A terminal colour, in the four bits above the flags: 1 red, 2 green, 3 yellow, 4 blue,
/// 5 magenta, 6 cyan, 7 white, 8 grey, and 9 to 15 the bright ones. 0 is none.
pub const INK_SHIFT: u16 = 10;
/// Figures of one width: a numbered list's marks, so "1." and "2." end at the same place and
/// their items' text starts at one x.
pub const FIGURES: u16 = 1 << 14;
/// Set by a terminal, as a command asked: italic keeps the face it has, `STRIKE` strikes the text
/// in its own colour, and two flags that mean nothing in a terminal's text are read as the two
/// below.
pub const TERM: u16 = 1 << 15;
/// With `TERM`: underlined.
pub const TERM_UNDERLINE: u16 = LINK;
/// With `TERM`: the text's colour as its ground.
pub const TERM_INVERSE: u16 = ADDED;

/// Text with the ranges to set apart and the ranges that open something when clicked. Spans
/// come in order and never overlap.
#[derive(Clone, Default, Debug, PartialEq)]
pub struct Rich {
    pub text: String,
    pub spans: Vec<(Range<usize>, u16)>,
    /// A web address, or `file:<path>:<line>` for a file in the project.
    pub links: Vec<(Range<usize>, String)>,
}

impl Rich {
    pub fn plain(text: &str) -> Rich {
        Rich { text: text.to_string(), ..Rich::default() }
    }

    fn push(&mut self, text: &str, flags: u16, link: Option<&str>) {
        if text.is_empty() {
            return;
        }
        let from = self.text.len();
        self.text.push_str(text);
        let to = self.text.len();
        if flags != 0 {
            match self.spans.last_mut() {
                Some((range, kind)) if range.end == from && *kind == flags => range.end = to,
                _ => self.spans.push((from..to, flags)),
            }
        }
        if let Some(target) = link {
            match self.links.last_mut() {
                Some((range, held)) if range.end == from && held == target => range.end = to,
                _ => self.links.push((from..to, target.to_string())),
            }
        }
    }

    /// Makes a part of the text a link. The part must sit inside one span or in none, and must
    /// not be a link already.
    fn link(&mut self, range: Range<usize>, target: &str) -> bool {
        let at = self.links.partition_point(|(r, _)| r.end <= range.start);
        if self.links.get(at).is_some_and(|(r, _)| r.start < range.end) {
            return false;
        }
        let i = self.spans.partition_point(|(r, _)| r.end <= range.start);
        if let Some((r, _)) = self.spans.get(i).filter(|(r, _)| r.start < range.end) {
            if r.start > range.start || r.end < range.end {
                return false;
            }
            let (whole, kind) = self.spans.remove(i);
            let parts = [(whole.start..range.start, kind), (range.clone(), kind | LINK), (range.end..whole.end, kind)];
            for (k, part) in parts.into_iter().filter(|p| !p.0.is_empty()).enumerate() {
                self.spans.insert(i + k, part);
            }
        } else {
            self.spans.insert(i, (range.clone(), LINK));
        }
        self.links.insert(at, (range, target.to_string()));
        true
    }

    fn is_blank(&self) -> bool {
        self.text.trim().is_empty()
    }

    /// Without the empty lines at its end.
    fn trimmed(mut self) -> Rich {
        let len = self.text.trim_end().len();
        self.text.truncate(len);
        self.spans.retain_mut(|(r, _)| {
            r.end = r.end.min(len);
            r.start < r.end
        });
        self.links.retain_mut(|(r, _)| {
            r.end = r.end.min(len);
            r.start < r.end
        });
        self
    }
}

#[derive(Clone, Debug, PartialEq)]
pub enum Block {
    /// Paragraphs, bullets and numbered lists, kept together so one selection can cross them.
    Text(Rich),
    Heading(u8, Rich),
    Code {
        lang: String,
        body: Rich,
    },
    /// The head row, the rows under it, and which columns sit at the right.
    Table {
        head: Vec<Rich>,
        rows: Vec<Vec<Rich>>,
        right: Vec<bool>,
    },
    Quote {
        body: Rich,
        depth: usize,
        alert: Option<&'static str>,
    },
    Math { source: String, expr: math::Expr },
    Checks(Vec<(bool, Rich)>),
    Rule,
    /// Pictures in a row, each with its caption and its file on this Mac. Two or more can be
    /// compared.
    Images(Vec<(String, String)>),
    /// A question to the person: choices to pick one or several of, or none for a free answer.
    Ask {
        question: String,
        multi: bool,
        options: Vec<String>,
        /// The options the agent recommends, by their place: any number of a question that takes
        /// several, at most one of the others.
        recommended: Vec<usize>,
    },
    /// Things the agent offers to do, each done only when its button is pressed: `run` with a
    /// task id, or `task` with the title of a task to file.
    Actions(Vec<(String, String)>),
    /// A fork's agent answering a review: one line per comment.
    Review(Vec<ReviewLine>),
}

/// One line of an agent's answer to a review.
#[derive(Clone, PartialEq, Debug)]
pub struct ReviewLine {
    /// The comment's number, or 0 for a note the agent leaves on a line of its own choosing.
    pub id: u32,
    pub kind: crate::model::ReplyKind,
    /// The commit a fix is in, when named.
    pub commit: String,
    /// For a note: the file and line, as `path:line`.
    pub place: String,
    pub text: String,
}

/// Reads one line of a `review` block: `#3 fixed a1b2c3d: text`, `#4 disagree: text`,
/// `#5 question: text`, or `note path:line: text`.
pub fn review_line(line: &str) -> Option<ReviewLine> {
    use crate::model::ReplyKind;
    let line = line.trim().trim_start_matches("- ");
    if let Some(rest) = line.strip_prefix("note ") {
        // The place ends at the first colon that is followed by a space: a path has none.
        let (place, text) = rest.split_once(": ")?;
        let (file, at) = place.trim().trim_matches('`').rsplit_once(':')?;
        at.parse::<u32>().ok()?;
        return (!text.trim().is_empty() && !file.is_empty()).then(|| ReviewLine {
            id: 0,
            kind: ReplyKind::Asks,
            commit: String::new(),
            place: place.trim().trim_matches('`').to_string(),
            text: text.trim().to_string(),
        });
    }
    let (head, text) = line.strip_prefix('#')?.split_once(':')?;
    let mut words = head.split_whitespace();
    let id = words.next()?.trim_end_matches('.').parse::<u32>().ok().filter(|id| *id > 0)?;
    let kind = match words.next()?.to_ascii_lowercase().as_str() {
        "fixed" | "done" | "changed" => ReplyKind::Fixed,
        "disagree" | "disagrees" | "wontfix" | "kept" => ReplyKind::Disagrees,
        "question" | "asks" | "ask" => ReplyKind::Asks,
        _ => ReplyKind::Said,
    };
    let commit = words
        .next()
        .map(|w| w.trim_matches('`').to_string())
        .filter(|w| w.len() >= 7 && w.len() <= 40 && w.chars().all(|c| c.is_ascii_hexdigit()))
        .unwrap_or_default();
    (!text.trim().is_empty()).then(|| ReviewLine { id, kind, commit, place: String::new(), text: text.trim().to_string() })
}

/// The names of things the window can open, ready to look up: each with what it opens, and
/// whether it counts only when written as code. Built once per change of names, so linking a
/// message is one pass over its words, not one search per name.
#[derive(Default, Debug)]
pub struct LinkNames {
    /// By name: the first entry that counts anywhere and the first that counts only as code,
    /// each with its place in the list given (the first place wins words two names share) and
    /// what it opens. Code-only text falls through to a later plain entry, as a search per name did.
    by_name: std::collections::HashMap<String, [Option<(usize, String)>; 2]>,
}

impl LinkNames {
    pub fn new(names: &[(String, String, bool)]) -> LinkNames {
        let mut by_name: std::collections::HashMap<String, [Option<(usize, String)>; 2]> = Default::default();
        // A name is written as one word of `part_of_name` letters; others could never match.
        let words = names.iter().enumerate().filter(|(_, n)| n.0.len() >= 3 && n.0.chars().all(part_of_name));
        for (at, (name, target, code_only)) in words {
            by_name.entry(name.clone()).or_default()[usize::from(*code_only)].get_or_insert((at, target.clone()));
        }
        LinkNames { by_name }
    }
}

/// The letters a name is made of: a word with these around it is a longer name, not this one.
fn part_of_name(c: char) -> bool {
    c.is_alphanumeric() || matches!(c, '-' | '_' | '/' | '.')
}

/// Makes the names of things the window can open into links. A commit's id written as code
/// links too, to `commit:<id>`.
pub fn link_names(blocks: &mut [Block], names: &LinkNames) {
    let mark = |rich: &mut Rich| {
        // Each run of name letters is one word. The name is the whole word, or the word up to a
        // full stop that ends the sentence; one inside a file name is part of the word.
        let mut found: Vec<(Range<usize>, &String)> = Vec::new();
        let text = rich.text.as_str();
        let mut at = 0;
        while at < text.len() {
            let Some(start) = text[at..].find(part_of_name).map(|i| at + i) else { break };
            let end = text[start..].find(|c: char| !part_of_name(c)).map_or(text.len(), |i| start + i);
            at = end;
            let word = &text[start..end];
            let ends = |len: usize| match word[len..].chars().next() {
                None => true,
                Some('.') => !word[len + 1..].chars().next().is_some_and(char::is_alphanumeric),
                Some(_) => false,
            };
            let as_code = |len: usize| rich.spans.iter().any(|(r, kind)| kind & MONO != 0 && r.start <= start && start + len <= r.end);
            let best = word
                .char_indices()
                .map(|(i, _)| i)
                .skip(1)
                .chain([word.len()])
                .filter(|len| ends(*len))
                .filter_map(|len| names.by_name.get(&word[..len]).map(|n| (len, n)))
                .flat_map(|(len, [plain, code])| {
                    let code = code.as_ref().filter(|_| as_code(len));
                    [plain.as_ref(), code].into_iter().flatten().map(move |n| (len, n))
                })
                .min_by_key(|(_, (place, _))| *place);
            if let Some((len, (_, target))) = best {
                found.push((start..start + len, target));
            }
        }
        for (range, target) in found {
            rich.link(range, target);
        }
        let ids: Vec<Range<usize>> =
            rich.spans.iter().filter(|(r, kind)| kind & MONO != 0 && is_commit(&rich.text[r.clone()])).map(|(r, _)| r.clone()).collect();
        for range in ids {
            let target = format!("commit:{}", &rich.text[range.clone()]);
            rich.link(range, &target);
        }
    };
    for block in blocks {
        match block {
            Block::Text(rich) | Block::Heading(_, rich) | Block::Quote { body: rich, .. } => mark(rich),
            Block::Checks(items) => items.iter_mut().for_each(|(_, rich)| mark(rich)),
            Block::Table { head, rows, .. } => head.iter_mut().chain(rows.iter_mut().flatten()).for_each(&mark),
            _ => {}
        }
    }
}

/// A commit's id as git prints it: 7 to 40 hex digits, with a digit and a letter among them.
fn is_commit(text: &str) -> bool {
    (7..=40).contains(&text.len())
        && text.bytes().all(|b| b.is_ascii_digit() || (b'a'..=b'f').contains(&b))
        && text.bytes().any(|b| b.is_ascii_digit())
        && text.bytes().any(|b| b.is_ascii_lowercase())
}

/// The places in a message where a file is named as `[@name]`, each from its `[` to its `]`.
pub fn chip_ranges(text: &str) -> Vec<Range<usize>> {
    let mut found = Vec::new();
    let mut from = 0;
    while let Some(at) = text[from..].find("[@") {
        let start = from + at;
        let Some(end) = text[start..].find([']', '\n']) else { break };
        if end > 2 && text[start + end..].starts_with(']') {
            found.push(start..start + end + 1);
        }
        from = start + end + 1;
    }
    found
}

/// A person's message as it is read: said as written, with each file it names as
/// `[@name](path)` shown as a tag that opens the file, drawn as the message box draws it. A file
/// that is not there any more is struck through, and its tag says so when pressed.
pub fn mentions(text: &str, base: Option<&Path>) -> Rich {
    // A message from before files stood in the text lists them after it: they lead it here.
    let led;
    let text = match text.rsplit_once("\n\nAttached files:\n") {
        Some((body, list)) if list.lines().all(|l| l.starts_with("- ")) => {
            let tags: String = list
                .lines()
                .map(|l| format!("[@{}]({}) ", l[2..].rsplit('/').next().unwrap_or(&l[2..]).replace(['[', ']'], ""), &l[2..]))
                .collect();
            led = format!("{tags}{body}");
            led.as_str()
        }
        _ => text,
    };
    let mut rich = Rich::default();
    let mut at = 0;
    for range in chip_ranges(text) {
        if range.start < at {
            continue;
        }
        let Some(path) = text[range.end..].strip_prefix('(').and_then(|rest| rest.find(')').map(|end| &rest[..end])) else { continue };
        rich.push(&text[at..range.start], 0, None);
        let name = &text[range.start + 2..range.end - 1];
        let gone = local(path, base).is_none() && moved_task_file(path, base).is_none();
        let target = file_target(path, "", base).or_else(|| moved_task_file(path, base)).or_else(|| gone.then(|| format!("gone:{path}")));
        // The brackets stay in the text, unseen, so a copy reads as written and the tag gets
        // its sign where they are.
        rich.push("[@", CHIP | UNSEEN, target.as_deref());
        rich.push(name, if gone { CHIP | STRIKE } else { CHIP }, target.as_deref());
        rich.push("]", CHIP | UNSEEN, target.as_deref());
        at = range.end + path.len() + 2;
    }
    rich.push(&text[at..], 0, None);
    rich
}

/// A file in a task's folder, named where the folder was when the message was sent: the task
/// has moved to another state since, and its folder with it.
fn moved_task_file(path: &str, base: Option<&Path>) -> Option<String> {
    let named = match base {
        Some(base) if !path.starts_with('/') => base.join(path),
        _ => Path::new(path).to_path_buf(),
    };
    file_target(crate::files::moved_task_file(&named)?.to_str()?, "", base)
}

/// One answer to a question an agent asked: the question, the choices picked, what was written.
#[derive(Clone, Debug, Default, PartialEq)]
pub struct Answer {
    pub question: String,
    pub picks: Vec<String>,
    pub note: String,
}

/// What an agent writes at the end of a choice it recommends. It marks the choice and is no part
/// of its text, so an answer never repeats it.
const RECOMMENDED: &str = "(recommended)";

/// One question of an `ask` block, from its lines and its choices as written.
fn ask_block(question: &[&str], multi: bool, choices: &[&str]) -> Block {
    let mut recommended = Vec::new();
    let options = choices
        .iter()
        .enumerate()
        .map(|(i, choice)| {
            let choice = choice.trim();
            let mut text = choice;
            // An agent can write the marker more than once.
            while let Some(at) = text.len().checked_sub(RECOMMENDED.len())
                && text.get(at..).is_some_and(|end| end.eq_ignore_ascii_case(RECOMMENDED))
            {
                text = text[..at].trim_end();
            }
            // A choice of the marker alone has no other text to show.
            if text.is_empty() || text == choice {
                return choice.to_string();
            }
            // Only one choice can be picked, so only the first marked one can be recommended.
            if multi || recommended.is_empty() {
                recommended.push(i);
            }
            text.to_string()
        })
        .collect();
    Block::Ask { question: line_text(&question.join(" ")), multi, options, recommended }
}

/// The message that answers questions, as it is sent: each question quoted, its picks as a
/// list, what was written under them; then, after an empty line, anything else the person says.
pub fn answer_text(answers: &[Answer], rest: &str) -> String {
    let mut parts: Vec<String> = answers
        .iter()
        .map(|a| {
            let mut out = format!("> {}", a.question);
            for pick in &a.picks {
                out.push_str(&format!("\n- {pick}"));
            }
            // An empty line ends an answer, so what was written has none.
            for line in a.note.lines().map(str::trim).filter(|l| !l.is_empty()) {
                out.push_str(&format!("\n{line}"));
            }
            out
        })
        .collect();
    if !rest.trim().is_empty() {
        parts.push(rest.trim().to_string());
    }
    parts.join("\n\n")
}

/// Whether `text` opens an `ask` block, with either fence the parser takes and in any case.
pub fn has_ask(text: &str) -> bool {
    text.lines().any(|line| {
        let line = line.trim_start();
        (line.starts_with("```") || line.starts_with("~~~"))
            && line.trim_start_matches(['`', '~']).split_whitespace().next().is_some_and(|lang| lang.eq_ignore_ascii_case("ask"))
    })
}

/// Reads such a message back: the answers, and what else was said after them. None when the
/// text does not start with an answer.
pub fn answers(text: &str) -> Option<(Vec<Answer>, String)> {
    let mut out: Vec<Answer> = Vec::new();
    let (mut open, mut at) = (false, 0);
    for line in text.split('\n') {
        let from = at;
        at += line.len() + 1;
        if let Some(question) = line.strip_prefix("> ") {
            out.push(Answer { question: question.trim().to_string(), ..Default::default() });
            open = true;
        } else if line.trim().is_empty() {
            open = false;
        } else if !open {
            // Not under a question: the rest is the person's own message.
            return (!out.is_empty()).then(|| (out, text[from..].trim().to_string()));
        } else if let (Some(pick), Some(last)) = (line.strip_prefix("- "), out.last_mut()) {
            last.picks.push(pick.trim().to_string());
        } else if let Some(last) = out.last_mut() {
            if !last.note.is_empty() {
                last.note.push('\n');
            }
            last.note.push_str(line.trim());
        }
    }
    (!out.is_empty()).then_some((out, String::new()))
}

/// Keep the source intact for selection and copying. Colour it once when parsing the block.
fn code_spans(lang: &str, body: &str) -> Vec<(Range<usize>, u16)> {
    let mut spans = Vec::new();
    if !matches!(lang, "diff" | "patch") {
        return syntax(lang, body);
    }
    let mut at = 0;
    for line in body.split('\n') {
        let kind = if line.starts_with("+++") || line.starts_with("---") || line.starts_with("@@") {
            DIM
        } else if line.starts_with('+') {
            ADDED
        } else if line.starts_with('-') {
            REMOVED
        } else {
            0
        };
        if kind != 0 && !line.is_empty() {
            spans.push((at..at + line.len(), kind));
        }
        at += line.len() + 1;
    }
    spans
}

fn syntax(lang: &str, body: &str) -> Vec<(Range<usize>, u16)> {
    let comment = match lang {
        "py" | "python" | "sh" | "shell" | "bash" | "zsh" | "rb" | "ruby" | "yaml" | "yml" | "toml" => "#",
        "sql" => "--",
        "go" | "golang" | "js" | "javascript" | "jsx" | "ts" | "typescript" | "tsx" | "json" | "jsonc"
        | "rs" | "rust" | "c" | "cpp" | "c++" | "cs" | "java" | "swift" | "kotlin" | "php" | "dart" => "//",
        _ => return Vec::new(),
    };
    let mut spans = Vec::new();
    let mut i = 0;
    // Keep very large pasted files cheap, even with a token every other byte.
    if body.len() > 128 * 1024 {
        return spans;
    }
    while i < body.len() && spans.len() < 8192 {
        let start = i;
        let rest = &body[i..];
        let c = rest.chars().next().unwrap();
        let color = if rest.starts_with(comment) {
            i += rest.find('\n').unwrap_or(rest.len());
            8
        } else if comment != "#" && rest.starts_with("/*") {
            i += rest[2..].find("*/").map_or(rest.len(), |n| n + 4);
            8
        } else if matches!(c, '"' | '\'' | '`') {
            i += 1;
            let mut escaped = false;
            for ch in rest[1..].chars() {
                if ch == '\n' && c != '`' { break; }
                i += ch.len_utf8();
                if !escaped && ch == c { break; }
                escaped = !escaped && ch == '\\';
            }
            if body[i..].trim_start().starts_with(':') { 4 } else { 2 }
        } else if c.is_ascii_alphanumeric() || c == '_' {
            i += rest.find(|ch: char| !(ch.is_ascii_alphanumeric() || ch == '_')).unwrap_or(rest.len());
            let word = &body[start..i];
            match word {
                "true" | "false" | "nil" | "null" | "True" | "False" | "None" | "undefined" | "self" | "this" => 3,
                "break" | "continue" | "return" | "if" | "else" | "elif" | "for" | "in" | "of" | "while" | "do" | "done" | "then" | "fi"
                | "package" | "import" | "export" | "from" | "as" | "const" | "let" | "var" | "type" | "struct" | "enum" | "interface"
                | "fn" | "func" | "def" | "function" | "class" | "async" | "await" | "go" | "defer" | "range" | "chan" | "map"
                | "pub" | "mut" | "impl" | "trait" | "use" | "mod" | "match" | "switch" | "case" | "default" | "new" | "try" | "catch"
                | "throw" | "except" | "with" | "end" | "yield" | "public" | "private" | "static" | "void" => 5,
                _ if c.is_ascii_digit() => 3,
                _ if lang == "sql" && matches!(word.to_ascii_lowercase().as_str(), "select" | "where" | "from" | "and" | "or" | "order" | "by" | "limit" | "join" | "on" | "insert" | "into" | "values" | "update" | "set" | "delete" | "group" | "as") => 5,
                _ if body[i..].trim_start().starts_with(['(', '!']) => 6,
                _ if c.is_ascii_uppercase() || body[i..].starts_with(':') => 4,
                _ => continue,
            }
        } else {
            i += c.len_utf8();
            continue;
        };
        spans.push((start..i, color << INK_SHIFT));
    }
    spans
}

#[test]
fn fenced_syntax_preserves_source_and_utf8_ranges() {
    // text: Go string delimiters are part of the highlighted source
    let src = "func main() { fmt.Println(\"hi 👋 //\") } // café\n  ";
    let blocks = parse(&format!("```go\n{src}\n```"), None);
    let [Block::Code { body, .. }] = &blocks[..] else { panic!() };
    assert_eq!(body.text, src);
    assert_eq!(body.spans.iter().map(|(range, ink)| (&src[range.clone()], ink >> INK_SHIFT)).collect::<Vec<_>>(),
        // text: expected verbatim Go tokens, including the quoted string
        [("func", 5), ("main", 6), ("Println", 6), ("\"hi 👋 //\"", 2), ("// café", 8)]);
    assert!(syntax("text", src).is_empty());
    assert!(syntax("py", &"1 ".repeat(100_000)).is_empty());
    assert_eq!(syntax("python", "def f(): # g").len(), 3);
    assert_eq!(syntax("json", r#"{"key":"a\"b"}"#).len(), 2);
}

thread_local! {
    /// Whether each path is a file, for the parse running: a message names a file many times, and
    /// each look is a disk read on the window's thread. Emptied when the parse ends, so a file
    /// made later is seen by the next parse.
    static FILES: std::cell::RefCell<Option<std::collections::HashMap<std::path::PathBuf, bool>>> =
        const { std::cell::RefCell::new(None) };
}

thread_local! {
    /// The folders of the project the message being parsed names, in the order it names them.
    /// A bare file name written after one, as in a list under "saved in docs/shots/", is looked
    /// for there. Set for the outermost parse only.
    static FOLDERS: std::cell::RefCell<Vec<std::path::PathBuf>> = const { std::cell::RefCell::new(Vec::new()) };
    // Only a rendered checkout page has a link base below the project root.
    static PAGE_ROOT: std::cell::RefCell<Option<std::path::PathBuf>> = const { std::cell::RefCell::new(None) };
}

/// The folders under `base` that `text` names with a slash: `docs/shots/`, `.agent/tmp/nav`.
fn named_folders(text: &str, base: &Path) -> Vec<std::path::PathBuf> {
    let plain = |c: char| c.is_alphanumeric() || matches!(c, '/' | '.' | '_' | '-' | '+' | '@');
    let mut found: Vec<std::path::PathBuf> = Vec::new();
    // Each word is looked up on disk once, and a long message stops being read after 256 of them.
    let mut looked = std::collections::HashSet::new();
    for word in text.split(|c: char| !plain(c)) {
        let word = word.trim_start_matches("./").trim_end_matches(['/', '.']);
        if word.len() < 3 || word.len() > 240 || !word.contains('/') || word.starts_with('/') || word.split('/').any(|p| p == ".." || p.is_empty()) {
            continue;
        }
        if found.len() >= 16 || looked.len() >= 256 {
            break;
        }
        if !looked.insert(word) {
            continue;
        }
        let folder = base.join(word);
        // A link that leads out of the project is not a folder of the project.
        if folder.is_dir() && stays_inside(&folder, base) {
            found.push(folder);
        }
    }
    found
}

/// Whether `file` is inside `base` once every symbolic link on the way is followed.
pub fn stays_inside(file: &Path, base: &Path) -> bool {
    match (std::fs::canonicalize(file), std::fs::canonicalize(base)) {
        (Ok(file), Ok(base)) => file.starts_with(base),
        _ => false,
    }
}

fn is_file(path: &Path) -> bool {
    if let Some(known) = FILES.with_borrow(|seen| seen.as_ref().and_then(|seen| seen.get(path).copied())) {
        return known;
    }
    let found = path.is_file();
    FILES.with_borrow_mut(|seen| {
        if let Some(seen) = seen {
            seen.insert(path.to_path_buf(), found);
        }
    });
    found
}

/// Cuts markdown into blocks. `base` is the project folder: a path that names a file in it
/// becomes a link to that file.
pub fn parse(text: &str, base: Option<&Path>) -> Vec<Block> {
    parse_page(text, base, None)
}

/// A project page can name a picture above its own directory. Conversations
/// keep the usual restriction on parent components.
pub fn parse_page(text: &str, base: Option<&Path>, picture_root: Option<&Path>) -> Vec<Block> {
    /// Ends the outermost parse's record of files, also when the parse panics.
    struct Forget;
    impl Drop for Forget {
        fn drop(&mut self) {
            FILES.with_borrow_mut(|seen| *seen = None);
            FOLDERS.with_borrow_mut(Vec::clear);
            PAGE_ROOT.set(None);
        }
    }
    let _forget = Forget;
    FILES.set(Some(std::collections::HashMap::new()));
    if let Some(base) = base {
        FOLDERS.set(named_folders(text, base));
    }
    PAGE_ROOT.set(picture_root.map(Path::to_path_buf));
    parse_blocks(text, base)
}

fn parse_blocks(text: &str, base: Option<&Path>) -> Vec<Block> {
    let lines: Vec<&str> = text.lines().collect();
    let mut blocks: Vec<Block> = Vec::new();
    let mut run = Rich::default();
    // Whether the running paragraph may take the next line as its continuation.
    let mut open = false;
    fn flush(blocks: &mut Vec<Block>, run: &mut Rich) {
        let done = std::mem::take(run).trimmed();
        if !done.is_blank() {
            blocks.push(Block::Text(done));
        }
    }
    let mut i = 0;
    while i < lines.len() {
        let line = lines[i].trim_end();
        let trimmed = line.trim_start();
        let indent = line.len() - trimmed.len();
        i += 1;

        if let Some((source, consumed)) = math::display(trimmed, &lines[i..]) {
            flush(&mut blocks, &mut run);
            open = false;
            if let Some(expr) = math::Expr::parse(&source) {
                blocks.push(Block::Math { source, expr });
            } else {
                blocks.push(Block::Text(Rich { text: lines[i-1..i+consumed].join("\n"), ..Rich::default() }));
            }
            i += consumed;
            continue;
        }
        if let Some(fence) = code_fence_start(trimmed) {
            flush(&mut blocks, &mut run);
            open = false;
            let lang = trimmed.trim_start_matches(['`', '~']).split_whitespace().next().unwrap_or("").to_lowercase();
            let mut body: Vec<&str> = Vec::new();
            while i < lines.len() && !lines[i].trim_start().starts_with(fence) {
                // A block written inside a list keeps its own indent only.
                body.push(lines[i].get(indent.min(lines[i].len() - lines[i].trim_start().len())..).unwrap_or(lines[i]));
                i += 1;
            }
            i += 1;
            let body = body.join("\n");
            if lang == "review" {
                let lines: Vec<ReviewLine> = body.lines().filter_map(review_line).collect();
                if !lines.is_empty() {
                    blocks.push(Block::Review(lines));
                }
                continue;
            }
            if lang == "actions" {
                let offered: Vec<(String, String)> = body
                    .lines()
                    .map(|l| l.trim().trim_start_matches("- "))
                    .map(|l| l.split_once(' ').unwrap_or((l, "")))
                    // What an offer is about is one argument of a command: never an option.
                    .filter(|(_, about)| !about.trim().trim_matches('`').starts_with('-'))
                    .filter(|(kind, about)| match *kind {
                        "run" | "task" | "answer" | "review" | "merge" | "stop" | "stop-box" | "promote" | "undo" => !about.trim().is_empty(),
                        // A fork of the conversation's project, by its name alone.
                        "preview" => !about.trim().is_empty() && !about.trim().contains(char::is_whitespace),
                        // A secret this conversation's project lists, by its name alone.
                        "secret" => {
                            let name = about.trim().trim_matches('`');
                            !name.is_empty() && crate::views::secrets::name_fault(name).is_none()
                        }
                        // An MCP server for the person to add: its name, its address and why.
                        "mcp" => crate::loadout::asked(about).is_some(),
                        // The tasks whose screenshots to show, in the order to show them.
                        "screens" => !about.trim().is_empty(),
                        // A named task's answer: the task, then the answer.
                        "decide" => about.trim().split_once(' ').is_some_and(|(_, answer)| !answer.trim().is_empty()),
                        // A done task or a fork, then the person's feedback for it in the agent's words.
                        "reopen" | "rework" => about.trim().split_once(' ').is_some_and(|(_, feedback)| !feedback.trim().is_empty()),
                        // A project, then the message for its agent. Only the All Projects conversation takes it.
                        "handoff" => crate::views::all_projects::handoff_parts(about).is_some(),
                        // A fork's name, then the ids of the tasks it takes one after another.
                        "group" => about.split_whitespace().count() >= 2,
                        // These take a project, or nothing for the conversation's own.
                        "queue" | "stop-queue" | "approve" | "push" => true,
                        _ => false,
                    })
                    .map(|(kind, about)| (kind.to_string(), about.trim().trim_matches('`').to_string()))
                    .collect();
                if !offered.is_empty() {
                    blocks.push(Block::Actions(offered));
                }
                continue;
            }
            if lang == "ask" {
                // One block may hold several questions: a line that is not a choice starts the
                // next one once the last has its choices, or after an empty line.
                let (mut question, mut options, mut multi, mut gap): (Vec<&str>, Vec<&str>, bool, bool) =
                    (Vec::new(), Vec::new(), false, false);
                let mut asked = Vec::new();
                for line in body.lines().map(str::trim) {
                    if line.is_empty() {
                        gap = true;
                    } else if let Some((_, option)) = check_item(line) {
                        multi = true;
                        options.push(option);
                    } else if let Some(option) = ["- ( ) ", "- () ", "- ", "* "].iter().find_map(|m| line.strip_prefix(m)) {
                        options.push(option);
                    } else {
                        if !question.is_empty() && (!options.is_empty() || gap) {
                            asked.push(ask_block(&question, multi, &std::mem::take(&mut options)));
                            question.clear();
                            multi = false;
                        }
                        question.push(line);
                    }
                    if !line.is_empty() {
                        gap = false;
                    }
                }
                if !question.is_empty() {
                    asked.push(ask_block(&question, multi, &options));
                }
                blocks.extend(asked);
                continue;
            }
            if !body.trim().is_empty() {
                let body = Rich { spans: code_spans(&lang, &body), text: body, links: Vec::new() };
                blocks.push(Block::Code { lang, body });
            }
            continue;
        }
        if trimmed.is_empty() {
            if !run.text.is_empty() && !run.text.ends_with("\n\n") {
                run.push(if run.text.ends_with('\n') { "\n" } else { "\n\n" }, 0, None);
            }
            open = false;
            continue;
        }
        // Tags that only fold a section: the section stays, the tags go.
        if matches!(trimmed, "<details>" | "</details>" | "<details open>") {
            continue;
        }
        if let Some(summary) = trimmed.strip_prefix("<summary>").and_then(|s| s.strip_suffix("</summary>")) {
            start_line(&mut run);
            inline(summary, BOLD, None, &mut run, base);
            open = false;
            continue;
        }
        if let Some((level, rest)) = heading(trimmed) {
            flush(&mut blocks, &mut run);
            open = false;
            let mut rich = Rich::default();
            inline(rest, 0, None, &mut rich, base);
            if !rich.is_blank() {
                blocks.push(Block::Heading(level, rich));
            }
            continue;
        }
        if is_rule(trimmed) {
            flush(&mut blocks, &mut run);
            open = false;
            blocks.push(Block::Rule);
            continue;
        }
        if trimmed.starts_with('>') {
            flush(&mut blocks, &mut run);
            open = false;
            let (depth, first) = quoted(trimmed, usize::MAX);
            let (alert, first) = callout(first);
            let mut inner = vec![first];
            let mut fence = code_fence_start(first);
            while i < lines.len() && lines[i].trim_start().starts_with('>') {
                let (level, next) = quoted(lines[i].trim_start(), depth);
                if level != depth {
                    break;
                }
                if let Some(end) = fence {
                    if next.trim_start().starts_with(end) {
                        fence = None;
                    }
                } else if next.trim_start().starts_with('>') || callout(next).0.is_some() {
                    break;
                } else {
                    fence = code_fence_start(next);
                }
                inner.push(next);
                i += 1;
            }
            let mut rich = Rich::default();
            for block in parse_blocks(&inner.join("\n"), base) {
                // Keep each level selectable as one piece.
                let piece = match block {
                    Block::Text(r) | Block::Heading(_, r) | Block::Quote { body: r, .. } => r,
                    Block::Math { expr, source } => Rich { text: expr.inline().unwrap_or(source), ..Rich::default() },
                    Block::Code { body, .. } => Rich { spans: vec![(0..body.text.len(), MONO)], text: body.text, links: Vec::new() },
                    Block::Checks(items) => {
                        let mut all = Rich::default();
                        for (done, item) in items {
                            start_line(&mut all);
                            all.push(if done { "✓  " } else { "○  " }, 0, None);
                            append(&mut all, &item);
                        }
                        all
                    }
                    // A quoted table keeps its words: a row to a line, its cells apart.
                    Block::Table { head, rows, .. } => {
                        let mut all = Rich::default();
                        for row in std::iter::once(head).chain(rows) {
                            start_line(&mut all);
                            for (n, cell) in row.iter().enumerate() {
                                if n > 0 {
                                    all.push("  ·  ", 0, None);
                                }
                                append(&mut all, cell);
                            }
                        }
                        all
                    }
                    Block::Rule | Block::Images(_) | Block::Ask { .. } | Block::Actions(_) | Block::Review(_) => {
                        continue;
                    }
                };
                if !rich.text.is_empty() {
                    rich.push("\n\n", 0, None);
                }
                append(&mut rich, &piece);
            }
            if alert.is_some() || !rich.is_blank() {
                blocks.push(Block::Quote { body: rich, depth, alert });
            }
            continue;
        }
        if trimmed.contains('|') && i < lines.len() && is_table_rule(lines[i]) {
            flush(&mut blocks, &mut run);
            open = false;
            let right: Vec<bool> = cells(lines[i]).iter().map(|c| c.ends_with(':') && !c.starts_with(':')).collect();
            let head: Vec<Rich> = cells(trimmed).iter().map(|c| cell(c, base)).collect();
            i += 1;
            let mut rows = Vec::new();
            while i < lines.len() && lines[i].contains('|') && !lines[i].trim().is_empty() {
                let mut row: Vec<Rich> = cells(lines[i]).iter().map(|c| cell(c, base)).collect();
                row.resize(head.len(), Rich::default());
                rows.push(row);
                i += 1;
            }
            blocks.push(Block::Table { head, rows, right });
            continue;
        }
        if let Some((done, rest)) = check_item(trimmed) {
            flush(&mut blocks, &mut run);
            open = false;
            let mut rich = Rich::default();
            inline(rest, 0, None, &mut rich, base);
            match blocks.last_mut() {
                Some(Block::Checks(items)) => items.push((done, rich)),
                _ => blocks.push(Block::Checks(vec![(done, rich)])),
            }
            continue;
        }
        if let Some(found) = pictures(trimmed, base) {
            flush(&mut blocks, &mut run);
            open = false;
            match blocks.last_mut() {
                Some(Block::Images(held)) => held.extend(found),
                _ => blocks.push(Block::Images(found)),
            }
            continue;
        }
        if let Some((mark, rest)) = list_item(trimmed) {
            start_line(&mut run);
            run.push(&"    ".repeat(indent / 2), 0, None);
            run.push(&mark, if mark.starts_with('•') { 0 } else { FIGURES }, None);
            inline(rest, 0, None, &mut run, base);
            open = true;
            continue;
        }
        // Writing. A line that follows another without a gap carries the same paragraph on,
        // unless the line before asked for a break.
        let (body, hard) = match line.strip_suffix('\\') {
            Some(body) => (body.trim_start(), true),
            None => (trimmed, lines[i - 1].ends_with("  ")),
        };
        if open && !run.text.ends_with('\n') {
            run.push(" ", 0, None);
        } else {
            start_line(&mut run);
        }
        inline(body, 0, None, &mut run, base);
        if hard {
            run.push("\n", 0, None);
        }
        open = true;
    }
    flush(&mut blocks, &mut run);
    blocks
}

/// A line that is only pictures, `![caption](file)` one after another: each with its file here.
fn pictures(line: &str, base: Option<&Path>) -> Option<Vec<(String, String)>> {
    let mut found = Vec::new();
    let mut rest = line.trim();
    // A list of pictures counts too.
    if let Some(item) = ["- ", "* "].iter().find_map(|m| rest.strip_prefix(m)) {
        rest = item.trim_start();
    }
    while !rest.is_empty() {
        // The mark is often written escaped, as `\![caption](file)`.
        rest = rest.strip_prefix('\\').unwrap_or(rest);
        let (caption, target, len) = link_at(rest.strip_prefix('!')?)
            .or_else(|| rest.strip_prefix("![](").and_then(|r| r.find(')').map(|end| ("", &r[..end], 3 + end + 1))))?;
        let file = link_path(target, base).filter(|f| crate::model::is_image(f))?;
        found.push((line_text(caption), file));
        rest = rest[1 + len..].trim_start();
    }
    (!found.is_empty()).then_some(found)
}

fn line_text(text: &str) -> String {
    cell(text, None).text
}

/// A path an agent wrote, as the file it names on this Mac. The agent's box holds the project
/// at another place, so a path that is not here is looked for by its end under the project.
pub fn local(path: &str, base: Option<&Path>) -> Option<String> {
    let path = path.strip_prefix("file://").unwrap_or(path);
    if path.is_empty() || path.len() > 400 || path.split('/').any(|p| p == "..") {
        return None;
    }
    let found = if path.starts_with('/') {
        let whole = Path::new(path);
        if is_file(whole) {
            Some(whole.to_path_buf())
        } else {
            let parts: Vec<&str> = path.split('/').filter(|p| !p.is_empty()).collect();
            base.and_then(|base| (1..parts.len()).map(|from| base.join(parts[from..].join("/"))).find(|p| is_file(p)))
        }
    } else {
        base.map(|base| base.join(path.trim_start_matches("./"))).filter(|p| is_file(p))
    };
    found.and_then(|p| p.to_str().map(str::to_string))
}

fn start_line(run: &mut Rich) {
    if !run.text.is_empty() && !run.text.ends_with('\n') {
        run.push("\n", 0, None);
    }
}

fn append(to: &mut Rich, from: &Rich) {
    let at = to.text.len();
    to.text.push_str(&from.text);
    to.spans.extend(from.spans.iter().map(|(r, k)| (r.start + at..r.end + at, *k)));
    to.links.extend(from.links.iter().map(|(r, t)| (r.start + at..r.end + at, t.clone())));
}

fn heading(line: &str) -> Option<(u8, &str)> {
    let level = line.bytes().take_while(|b| *b == b'#').count();
    let rest = line.get(level..)?;
    ((1..=6).contains(&level) && rest.starts_with(' ')).then(|| (level as u8, rest.trim().trim_end_matches('#').trim_end()))
}

fn is_rule(line: &str) -> bool {
    let packed: String = line.chars().filter(|c| !c.is_whitespace()).collect();
    packed.len() >= 3 && ["-", "*", "_"].iter().any(|c| packed.chars().all(|p| c.starts_with(p)))
}

fn code_fence_start(line: &str) -> Option<&'static str> {
    ["```", "~~~"].into_iter().find(|f| line.trim_start().starts_with(f))
}

fn quoted(mut line: &str, limit: usize) -> (usize, &str) {
    let mut depth = 0;
    while depth < limit
        && let Some(rest) = line.trim_start().strip_prefix('>')
    {
        depth += 1;
        line = rest.strip_prefix(' ').unwrap_or(rest);
    }
    (depth, line)
}

fn callout(line: &str) -> (Option<&'static str>, &str) {
    if let Some((kind, body)) = line.trim_start().strip_prefix("[!").and_then(|s| s.split_once(']'))
        && (body.is_empty() || body.starts_with(char::is_whitespace))
        && let Some(name) = ["Note", "Tip", "Warning", "Important", "Caution"].into_iter().find(|name| kind.eq_ignore_ascii_case(name))
    {
        return (Some(name), body.trim_start());
    }
    (None, line)
}

pub fn is_table_rule(line: &str) -> bool {
    let t = line.trim();
    t.contains('-') && t.contains('|') && t.chars().all(|c| matches!(c, '|' | '-' | ':' | ' '))
}

fn cells(line: &str) -> Vec<String> {
    let t = line.trim();
    let t = t.strip_prefix('|').unwrap_or(t);
    let t = t.strip_suffix('|').filter(|rest| !rest.ends_with('\\')).unwrap_or(t);
    let mut out = vec![String::new()];
    let mut chars = t.chars().peekable();
    let mut code = false;
    while let Some(c) = chars.next() {
        match c {
            '\\' if chars.peek() == Some(&'|') => {
                chars.next();
                out.last_mut().unwrap().push('|');
            }
            '`' => {
                code = !code;
                out.last_mut().unwrap().push(c);
            }
            '|' if !code => out.push(String::new()),
            _ => out.last_mut().unwrap().push(c),
        }
    }
    out.into_iter().map(|c| c.trim().to_string()).collect()
}

/// One line of writing with its marks taken out.
pub fn line(text: &str) -> Rich {
    cell(text, None)
}

fn cell(text: &str, base: Option<&Path>) -> Rich {
    let mut rich = Rich::default();
    inline(text, 0, None, &mut rich, base);
    rich
}

fn check_item(line: &str) -> Option<(bool, &str)> {
    let rest = ["- ", "* ", "+ "].iter().find_map(|m| line.strip_prefix(m))?;
    if let Some(rest) = rest.strip_prefix("[ ] ") {
        return Some((false, rest));
    }
    rest.strip_prefix("[x] ").or_else(|| rest.strip_prefix("[X] ")).map(|rest| (true, rest))
}

/// A list line's mark as it is shown, and what follows it.
fn list_item(line: &str) -> Option<(String, &str)> {
    if let Some(rest) = ["- ", "* ", "+ "].iter().find_map(|m| line.strip_prefix(m)) {
        return Some(("•  ".to_string(), rest));
    }
    let digits = line.bytes().take_while(|b| b.is_ascii_digit()).count();
    let rest = line.get(digits..)?;
    if digits == 0 || digits > 4 {
        return None;
    }
    let rest = rest.strip_prefix(". ").or_else(|| rest.strip_prefix(") "))?;
    Some((format!("{}.  ", &line[..digits]), rest))
}

/// One line's writing: its marks are taken out and what they marked is kept as spans.
fn inline(src: &str, flags: u16, link: Option<&str>, out: &mut Rich, base: Option<&Path>) {
    let bytes = src.as_bytes();
    let mut plain = String::new();
    let mut i = 0;
    macro_rules! settle {
        () => {
            if !plain.is_empty() {
                words(&std::mem::take(&mut plain), flags, link, out, base);
            }
        };
    }
    while i < src.len() {
        let rest = &src[i..];
        let c = rest.chars().next().unwrap();
        let before = src[..i].chars().next_back();
        match c {
            '$' if before != Some('$') && !rest.starts_with("$$") => {
                if let Some((src, tail)) = rest[1..].split_once('$')
                    && !src.is_empty() && src == src.trim()
                    && !src.contains('`')
                    && !(src.starts_with(|c: char| c.is_ascii_digit()) && src.contains(char::is_whitespace)
                        && !src.contains(['+', '-', '=', '*', '/', '^', '_']))
                    && !tail.starts_with(|c: char| c.is_alphanumeric() || matches!(c, '$' | '{' | '_'))
                    && !src.ends_with('\\')
                {
                    settle!();
                    let raw = &rest[..src.len() + 2];
                    if let Some(text) = math::Expr::parse(src).and_then(|e| e.inline()) {
                        out.push(&text, flags | ITALIC, link);
                    } else {
                        out.push(raw, flags, link);
                    }
                    i += raw.len();
                    continue;
                }
            }
            // An escaped picture mark still means the picture.
            '\\' if rest.starts_with("\\![")
                && link.is_none()
                && link_at(&rest[2..]).is_some_and(|(label, target, _)| file_target(target, label, base).is_some()) =>
            {
                i += 1;
                continue;
            }
            '\\' => {
                match rest[1..].chars().next() {
                    Some(next) if next.is_ascii_punctuation() => {
                        plain.push(next);
                        i += 1 + next.len_utf8();
                    }
                    _ => {
                        plain.push('\\');
                        i += 1;
                    }
                }
                continue;
            }
            '`' => {
                let ticks = rest.bytes().take_while(|b| *b == b'`').count();
                let mark = &rest[..ticks];
                if let Some(end) = rest[ticks..].find(mark) {
                    settle!();
                    let mut code = &rest[ticks..ticks + end];
                    if code.len() > 2 && code.starts_with(' ') && code.ends_with(' ') {
                        code = &code[1..code.len() - 1];
                    }
                    let file = if link.is_none() { file_ref(code, base) } else { None };
                    out.push(code, flags | MONO | if file.is_some() { LINK } else { 0 }, file.as_deref().or(link));
                    i += ticks + end + ticks;
                    continue;
                }
            }
            '*' | '_' => {
                let n = rest.bytes().take_while(|b| *b == bytes[i]).count().min(3);
                let after = rest[n..].chars().next();
                // An underscore inside a word is part of the word.
                let opens = after.is_some_and(|a| !a.is_whitespace()) && (c == '*' || !before.is_some_and(|b| b.is_alphanumeric()));
                if opens && let Some(end) = closing(&rest[n..], &rest[..n], c == '_') {
                    settle!();
                    let add = match n {
                        1 => ITALIC,
                        2 => BOLD,
                        _ => BOLD | ITALIC,
                    };
                    inline(&rest[n..n + end], flags | add, link, out, base);
                    i += n + end + n;
                    continue;
                }
                plain.push_str(&rest[..n]);
                i += n;
                continue;
            }
            '~' if rest.starts_with("~~") => {
                if let Some(end) = closing(&rest[2..], "~~", false) {
                    settle!();
                    inline(&rest[2..2 + end], flags | STRIKE, link, out, base);
                    i += 2 + end + 2;
                    continue;
                }
            }
            '[' => {
                // A footnote mark reads as its number.
                if let Some(end) = rest.strip_prefix("[^").and_then(|r| r.find(']')) {
                    plain.push('[');
                    plain.push_str(&rest[2..2 + end]);
                    plain.push(']');
                    i += 2 + end + 1;
                    if src[i..].starts_with(':') {
                        i += 1;
                    }
                    continue;
                }
                if let Some((label, target, len)) = link_at(rest) {
                    settle!();
                    let web = opens_safely(target);
                    let to = if web { Some(target.to_string()) } else { file_target(target, label, base) };
                    match to {
                        Some(to) if link.is_none() && web => web_link(label, &to, flags, out, base, true),
                        Some(to) if link.is_none() => {
                            let from = out.text.len();
                            inline(label, flags | LINK, Some(&to), out, base);
                            if let Some(name) = file_note(&out.text[from..], &to, base) {
                                out.push(&format!(" ({name})"), (flags & !LINK) | DIM, None);
                            }
                        }
                        _ => inline(label, flags, link, out, base),
                    }
                    i += len;
                    continue;
                }
            }
            // A picture inside a line reads as a link to it.
            '!' if rest.starts_with("![") => {
                if let Some((label, target, len)) = link_at(&rest[1..])
                    && let Some(to) = file_target(target, label, base).filter(|_| link.is_none())
                {
                    settle!();
                    inline(if label.is_empty() { "picture" } else { label }, flags | LINK, Some(&to), out, base);
                    i += 1 + len;
                    continue;
                }
            }
            '<' => {
                if let Some(end) = rest.find('>') {
                    let inner = &rest[1..end];
                    if opens_safely(inner) && link.is_none() {
                        settle!();
                        web_link(inner, inner, flags, out, base, false);
                        i += end + 1;
                        continue;
                    }
                    if matches!(inner, "br" | "br/" | "br /") {
                        settle!();
                        out.push("\n", 0, None);
                        i += end + 1;
                        continue;
                    }
                }
            }
            _ => {}
        }
        plain.push(c);
        i += c.len_utf8();
    }
    settle!();
}

/// Where the closing mark of an emphasis sits in what follows its opening mark.
fn closing(rest: &str, mark: &str, word: bool) -> Option<usize> {
    let mut from = 0;
    while let Some(found) = rest[from..].find(mark) {
        let at = from + found;
        let before = rest[..at].chars().next_back();
        let after = rest[at + mark.len()..].chars().next();
        let escaped = before == Some('\\');
        // A longer run of the same mark belongs to another emphasis.
        let longer = after.is_some_and(|a| mark.starts_with(a)) && mark.len() < 3;
        let closes = before.is_some_and(|b| !b.is_whitespace()) && !(word && after.is_some_and(|a| a.is_alphanumeric()));
        if at > 0 && closes && !escaped && !longer {
            return Some(at);
        }
        from = at + if longer { rest[at..].bytes().take_while(|b| mark.as_bytes()[0] == *b).count() } else { mark.len() };
        if from >= rest.len() {
            break;
        }
    }
    None
}

/// `[label](target)` at the start of the text: the label, the target and the length of it all.
fn link_at(rest: &str) -> Option<(&str, &str, usize)> {
    let mut depth = 0;
    let mut close = None;
    for (at, c) in rest.char_indices() {
        match c {
            '[' => depth += 1,
            ']' => {
                depth -= 1;
                if depth == 0 {
                    close = Some(at);
                    break;
                }
            }
            _ => {}
        }
    }
    let close = close?;
    let after = rest[close + 1..].strip_prefix('(')?;
    let end = after.find(')')?;
    let target = after[..end].split_whitespace().next().unwrap_or("");
    (!target.is_empty() && close > 1).then(|| (&rest[1..close], target, close + 2 + end + 1))
}

/// Only web and mail addresses open from a click: nothing that names a local program or file,
/// and nothing a browser's own rules cannot read.
fn opens_safely(target: &str) -> bool {
    (target.starts_with("https://") || target.starts_with("http://") || target.starts_with("mailto:"))
        && !target.contains(char::is_whitespace)
        && web_address(target).is_some()
}

/// A web or mail address as a browser reads it: its host in ASCII (`xn--…` for a name written in
/// other letters), no backslash or sign-in part left to be read two ways. The window shows this
/// form and opens this form, so the address a person reads is the one that opens.
pub fn web_address(target: &str) -> Option<url::Url> {
    let url = url::Url::parse(target).ok()?;
    match url.scheme() {
        "http" | "https" => url.host_str().is_some().then_some(url),
        "mailto" => Some(url),
        _ => None,
    }
}

/// The host a web address opens, in lowercase ASCII. None for a mail address.
pub fn web_host(target: &str) -> Option<String> {
    web_address(target)?.host_str().map(|host| host.trim_end_matches('.').to_lowercase())
}

/// A character that draws as nothing or reorders the text around it, or a control character.
fn unseen(c: char) -> bool {
    crate::model::hidden_char(c) || c.is_control()
}

/// Endings of file names that are no ending of a host name: a label such as `Next.js` or
/// `config.yaml` names a file or a product, never a site.
const NOT_HOSTS: &[&str] = &[
    "js", "jsx", "tsx", "mjs", "cjs", "json", "yaml", "yml", "toml", "txt", "cpp", "hpp", "cc", "java", "swift", "css", "scss", "html", "htm",
    "lock", "rb", "php", "png", "jpg", "jpeg", "gif", "svg", "webp", "pdf", "zip", "gz", "tar", "log", "xml", "csv", "sql", "exe", "dll",
    "bin", "ini", "cfg", "conf", "env", "mdx", "vue", "lua", "ex", "exs", "erl", "hs", "tf", "proto", "patch", "diff", "bak", "tmp", "wasm",
    "jar", "bat", "plist", "xcodeproj", "gradle", "ipynb", "cast", "mod", "sum",
];

/// Endings of file names that host names end in too (`.rs` is Serbia's, `.md` Moldova's). A
/// label with one of them is taken for the file only when the link opens a file of that name.
const FILE_OR_HOST: &[&str] = &["rs", "md", "py", "sh", "ts", "go", "kt", "pl", "cs", "ml", "so", "st", "ps", "pm", "mk"];

/// The host names a link's label shows, in lowercase and as written (a name in other letters
/// stays in them), each with the word it was read from. A name is a run of letters, digits, `-`
/// and `.`, wherever it sits: `Login:github.com`, `github.com|docs` and `github.com›login` name
/// github.com as `github.com login` does. The full stops of other scripts (U+3002, U+FF0E,
/// U+FF61, U+2024) read as dots, as a browser reads them in a host.
///
/// A run counts when it follows `://`, or when it reads as a host: two or more parts, the last
/// one letters only (or `xn--…`), or four numbers of an address. Not counted: what follows a `/`
/// in the same word (a path), a version (`v1.2`), a call (`foo.bar()`), and a name that ends as
/// only files do (`Next.js`).
fn label_hosts(label: &str) -> Vec<(String, String)> {
    let label: String = label.chars().map(|c| if matches!(c, '\u{3002}' | '\u{ff0e}' | '\u{ff61}' | '\u{2024}') { '.' } else { c }).collect();
    let of_name = |c: char| c.is_alphanumeric() || c == '-' || c == '.';
    let mut found = Vec::new();
    let mut at = 0;
    while at < label.len() {
        let Some(c) = label[at..].chars().next() else { break };
        if !of_name(c) {
            at += c.len_utf8();
            continue;
        }
        let end = label[at..].find(|c: char| !of_name(c)).map_or(label.len(), |n| at + n);
        let (before, after) = (&label[..at], &label[end..]);
        let word = label[at..end].trim_matches('.');
        let host = word.to_lowercase();
        at = end;
        if before.ends_with("://") {
            found.push((host, word.to_string()));
            continue;
        }
        // A path, a query or a fragment of the address before it in the same word.
        let glued = |mark: char| before.strip_suffix(mark).is_some_and(|b| b.chars().next_back().is_some_and(|c| !c.is_whitespace()));
        if ['/', '?', '#', '=', '&'].into_iter().any(glued) || after.starts_with('(') {
            continue;
        }
        let parts: Vec<&str> = host.split('.').collect();
        let named = parts.len() >= 2 && parts.iter().all(|p| !p.is_empty());
        let ending = parts.last().copied().unwrap_or("");
        let name = ending.starts_with("xn--") || (ending.chars().count() >= 2 && ending.chars().all(char::is_alphabetic) && !NOT_HOSTS.contains(&ending));
        let number = parts.len() == 4 && parts.iter().all(|p| p.parse::<u8>().is_ok());
        if named && (name || number) {
            found.push((host, word.to_string()));
        }
    }
    found
}

/// The host to print after a web link's label, when the label would mislead: it shows a host
/// that is not the one the link opens, or holds a character that hides or reorders text. A label
/// in plain words gets none. `label` is the label as drawn.
///
/// A shown host agrees with the link when the link opens it, its `www.`, or a part of it
/// (`example.com docs` for docs.example.com). A file's name agrees when the link opens a file of
/// that name (`main.rs` for …/src/main.rs).
fn host_note(label: &str, hidden: bool, target: &str) -> Option<String> {
    let host = web_host(target)?;
    let address = web_address(target)?;
    let file = address.path_segments().and_then(|mut parts| parts.next_back()).unwrap_or("").to_lowercase();
    let agrees = |(shown, word): &(String, String)| {
        let shown = shown.strip_prefix("www.").unwrap_or(shown);
        let opened = host.strip_prefix("www.").unwrap_or(&host);
        let part_of = opened == shown || opened.strip_suffix(shown).is_some_and(|sub| sub.ends_with('.'));
        let ending = shown.rsplit('.').next().unwrap_or("");
        part_of || (FILE_OR_HOST.contains(&ending) && !file.is_empty() && word.to_lowercase() == file)
    };
    (hidden || !label_hosts(label).iter().all(agrees)).then_some(host)
}

/// Writes a web link: its label, with every hidden character as its code, then the host it
/// opens when the label would mislead about it, muted and not part of the link.
fn web_link(label: &str, target: &str, flags: u16, out: &mut Rich, base: Option<&Path>, marked: bool) {
    let hidden = label.chars().any(unseen);
    let shown = crate::model::shown_line(label);
    let from = out.text.len();
    if marked {
        inline(&shown, flags | LINK, Some(target), out, base);
    } else {
        out.push(&shown, flags | LINK, Some(target));
    }
    if let Some(host) = host_note(&out.text[from..], hidden, target) {
        out.push(&format!(" ({host})"), (flags & !LINK) | DIM, None);
    }
}

/// The file to print after a file link's label, when the label would mislead: it shows a
/// file's name or a path, and the link opens another file, as `[README.md](.envrc)` does. Muted
/// and not part of the link, as a web link's host is. A label in plain words gets none, and
/// neither does one that names the file the link opens, with or without its line.
/// `label` is the label as drawn; `target` is `file:<path>:<line>`.
///
/// A word of the label reads as a file when its last part has an ending after a stem of two
/// characters or more (`notes.md`, `docs/guide.md`; not `e.g`, `and/or` or `v1.2`). A bare name
/// agrees with a file of that name. A path agrees only when the opened file's path ends with it,
/// so `.github/workflows/ci.yml` on a link to `tmp/ci.yml` gets the note, which is then the
/// opened file's path in the project.
fn file_note(label: &str, target: &str, base: Option<&Path>) -> Option<String> {
    let path = target.strip_prefix("file:")?.rsplit_once(':')?.0;
    let opened = Path::new(path).file_name()?.to_str()?;
    let names = label.split_whitespace().filter_map(|word| {
        let word = word.trim_matches(|c: char| matches!(c, '`' | '(' | ')' | '"' | '\'' | ',' | ';' | '!' | '?')).trim_end_matches(['.', ':']);
        // A line after the name (`task.md:13`) is no part of it.
        let word = match word.find(':') {
            Some(at) if word[at + 1..].starts_with(|c: char| c.is_ascii_digit()) => &word[..at],
            _ => word,
        };
        let name = word.rsplit('/').next().unwrap_or(word);
        let ending = |ext: &str| (1..=10).contains(&ext.len()) && ext.chars().all(char::is_alphanumeric) && ext.chars().any(char::is_alphabetic);
        name.rsplit_once('.').is_some_and(|(stem, ext)| stem.chars().count() >= 2 && ending(ext)).then_some(word.trim_start_matches("./"))
    });
    let names: Vec<&str> = names.collect();
    let lower = path.to_lowercase();
    let same = |word: &&str| match word.contains('/') {
        true => lower.strip_suffix(&word.to_lowercase()).is_some_and(|before| before.ends_with('/') || word.starts_with('/')),
        false => word.to_lowercase() == opened.to_lowercase(),
    };
    if names.is_empty() || names.iter().any(same) {
        return None;
    }
    // Beside a path, the name alone could be the same as the label's: the place tells them apart.
    let place = base.and_then(|base| Path::new(path).strip_prefix(base).ok()).and_then(Path::to_str).filter(|_| names.iter().any(|word| word.contains('/')));
    Some(crate::model::path_line(place.unwrap_or(opened)))
}

/// Plain writing, word by word: a web address or a project file's path becomes a link.
fn words(text: &str, flags: u16, link: Option<&str>, out: &mut Rich, base: Option<&Path>) {
    if link.is_some() || !(text.contains("://") || (base.is_some() && (text.contains('/') || text.contains('.')))) {
        return out.push(text, flags, link);
    }
    let mut plain = String::new();
    for piece in text.split_inclusive(char::is_whitespace) {
        let word = piece.trim_end();
        let core = word.trim_start_matches(['(', '"', '\'']).trim_end_matches(['.', ',', ';', ':', '!', '?', ')', '"', '\'']);
        let target = if opens_safely(core) { Some(core.to_string()) } else { file_ref(core, base) };
        match target {
            Some(target) if !core.is_empty() => {
                let at = word.find(core).unwrap_or(0);
                plain.push_str(&word[..at]);
                out.push(&std::mem::take(&mut plain), flags, None);
                if target == core {
                    web_link(core, &target, flags, out, base, false);
                } else {
                    out.push(core, flags | LINK, Some(&target));
                }
                plain.push_str(&piece[at + core.len()..]);
            }
            _ => plain.push_str(piece),
        }
    }
    out.push(&plain, flags, None);
}

/// Only explicit links on a checkout page can traverse parent directories.
/// Keep the original path so the picture reader still verifies the open file.
fn link_path(path: &str, base: Option<&Path>) -> Option<String> {
    if !path.split('/').any(|p| p == "..") {
        return local(path, base);
    }
    if path.len() > 400 || Path::new(path).is_absolute() {
        return None;
    }
    let file = base?.join(path);
    PAGE_ROOT.with_borrow(|root| {
        let root = root.as_ref()?;
        if !file.starts_with(root) || !stays_inside(&file, root) || !is_file(&file) {
            return None;
        }
        file.to_str().map(String::from)
    })
}

/// A link's target that names a file here, with its line when it has one.
fn file_target(target: &str, label: &str, base: Option<&Path>) -> Option<String> {
    // The line is written after the path as `:13`, `:13:5`, `#L13` or `#L13-L20`, or only in
    // the label: `[task.md:13](path/to/task.md)`.
    let digits = |text: &str| text.trim_start_matches('L').split(|c: char| !c.is_ascii_digit()).next().and_then(|n| n.parse::<u32>().ok());
    let (path, mark) = match target.split_once('#') {
        Some((path, mark)) => (path, digits(mark)),
        None => (target, None),
    };
    let mut parts = path.splitn(3, ':');
    let path = parts.next().unwrap_or(path);
    let named = parts.next().and_then(digits);
    let labelled = || label.trim_matches('`').split(':').nth(1).and_then(|part| part.parse::<u32>().ok());
    let line = named.or(mark).or_else(labelled).unwrap_or(1);
    // A chat picture can come from elsewhere on this Mac. A checkout page stays inside its project.
    let inside = |file: &str| {
        let file = Path::new(file);
        PAGE_ROOT.with_borrow(|root| root.as_deref().or(base).is_some_and(|root| file.starts_with(root) && stays_inside(file, root)))
    };
    link_path(path, base)
        .filter(|file| inside(file) || (crate::model::is_image(file) && PAGE_ROOT.with_borrow(Option::is_none)))
        .map(|file| format!("file:{file}:{line}"))
}

/// `path` or `path:line` that names a file in the project folder, as a link target.
fn file_ref(text: &str, base: Option<&Path>) -> Option<String> {
    let base = base?;
    let mut parts = text.splitn(3, ':');
    let path = parts.next()?;
    let line = parts.next().map(|l| l.parse::<u32>().ok());
    // What follows the path must be a line number, or nothing.
    if line == Some(None) || path.len() < 3 || path.len() > 240 {
        return None;
    }
    let named = path.contains('/') || path.rsplit_once('.').is_some_and(|(stem, ext)| !stem.is_empty() && (1..=5).contains(&ext.len()));
    let plain = path.chars().all(|c| c.is_alphanumeric() || matches!(c, '/' | '.' | '_' | '-' | '+' | '@'));
    if !named || !plain || path.starts_with('/') || path.split('/').any(|p| p == ".." || p.is_empty()) {
        return None;
    }
    // As written from the project folder, else a bare name in a folder the message names.
    let direct = Some(base.join(path)).filter(|file| is_file(file));
    let file = direct.or_else(|| {
        (!path.contains('/'))
            .then(|| FOLDERS.with_borrow(|folders| folders.iter().map(|f| f.join(path)).find(|file| is_file(file) && stays_inside(file, base))))
            .flatten()
    })?;
    if !stays_inside(&file, base) {
        return None;
    }
    file.to_str().map(|file| format!("file:{file}:{}", line.flatten().unwrap_or(1)))
}

/// Checks the parser against writing an agent sends. Returns what failed.
pub fn selftest() -> Vec<String> {
    let mut failed = Vec::new();
    let mut expect = |name: &str, ok: bool| {
        if !ok {
            failed.push(name.to_string());
        }
    };
    let text = |b: &Block| match b {
        Block::Text(r) | Block::Heading(_, r) | Block::Quote { body: r, .. } => r.text.clone(),
        _ => String::new(),
    };
    let flags = |r: &Rich, word: &str| {
        r.text
            .find(word)
            .and_then(|at| r.spans.iter().find(|(range, _)| range.start <= at && at + word.len() <= range.end).map(|s| s.1))
            .unwrap_or(0)
    };

    let b = parse("**Bold**, *italic*, ***both***, ~~gone~~, `code`, and a [link](https://example.com).", None);
    let Some(Block::Text(r)) = b.first() else { return vec!["inline: not text".into()] };
    expect("inline text", r.text == "Bold, italic, both, gone, code, and a link.");
    expect("bold", flags(r, "Bold") == BOLD);
    expect("italic", flags(r, "italic") == ITALIC);
    expect("both", flags(r, "both") == BOLD | ITALIC);
    expect("strike", flags(r, "gone") == STRIKE);
    expect("mono", flags(r, "code") == MONO);
    expect("link", flags(r, "link") == LINK && r.links.len() == 1 && r.links[0].1 == "https://example.com");

    let b = parse("Escaped: \\*not italic\\*, 5 \\< 7, snake_case_name and 2 * 3 * 4.", None);
    expect("escapes", b.first().map(text).as_deref() == Some("Escaped: *not italic*, 5 < 7, snake_case_name and 2 * 3 * 4."));
    expect("no spans in escapes", matches!(b.first(), Some(Block::Text(r)) if r.spans.is_empty()));

    let b = parse("# One\n## Two\ntext\n\n---\n\n> quoted\n> more\n", None);
    expect("headings", matches!(&b[..], [Block::Heading(1, _), Block::Heading(2, _), Block::Text(_), Block::Rule, Block::Quote { .. }]));
    let table = parse("> Item | Result\n> --- | ---\n> Check A | Passed\n> Check B | Pending", None);
    expect(
        "a quoted table keeps its rows",
        matches!(&table[..], [Block::Quote { body: r, .. }] if r.text == "Item  ·  Result\nCheck A  ·  Passed\nCheck B  ·  Pending"),
    );
    expect("quote joins", b.last().map(text).as_deref() == Some("quoted more"));

    let b = parse("- one\n- two\n  - nested\n\n1. First\n2. Second\n", None);
    expect("lists", b.first().map(text).as_deref() == Some("•  one\n•  two\n    •  nested\n\n1.  First\n2.  Second"));

    let b = parse("- [x] Done item\n- [ ] Open item\n", None);
    expect(
        "checks",
        matches!(&b[..], [Block::Checks(items)] if items.len() == 2 && items[0].0 && !items[1].0 && items[1].1.text == "Open item"),
    );

    let b = parse("| State | Count |\n|:--|--:|\n| Todo | `1` |\n| Done | 42 |\n", None);
    expect(
        "table",
        matches!(&b[..], [Block::Table { head, rows, right }] if head.len() == 2 && rows.len() == 2 && rows[0][1].text == "1" && *right == vec![false, true]),
    );

    let b = parse("Before\n```diff\n- old\n+ new\n```\nAfter", None);
    expect(
        "code",
        matches!(&b[..], [Block::Text(_), Block::Code { lang, body }, Block::Text(_)] if lang == "diff" && body.text == "- old\n+ new"),
    );
    expect("diff colours", code_spans("diff", "- old\n+ new") == vec![(0..5, REMOVED), (6..11, ADDED)]);

    let b = parse("A line with a hard break  \ncontinues here.\nand on.\n\nSee https://example.com/x. Done", None);
    expect(
        "breaks",
        b.first().map(text).as_deref() == Some("A line with a hard break\ncontinues here. and on.\n\nSee https://example.com/x. Done"),
    );
    expect("bare address", matches!(b.first(), Some(Block::Text(r)) if r.links.len() == 1 && r.links[0].1 == "https://example.com/x"));

    let b = parse("<details>\n<summary>More</summary>\n\nHidden.\n\n</details>\n\nNote.[^1]\n\n[^1]: The note.", None);
    expect("folds and notes", b.first().map(text).as_deref() == Some("More\n\nHidden.\n\nNote.[1]\n\n[1] The note."));

    let b = parse("[run](javascript:alert(1)) and [x](file:///etc/passwd)", None);
    expect("unsafe targets", matches!(b.first(), Some(Block::Text(r)) if r.links.is_empty()));

    let dir = std::env::temp_dir().join(format!("coop-gui-md-{}", std::process::id()));
    let _ = std::fs::create_dir_all(dir.join("src"));
    let _ = std::fs::write(dir.join("src/main.rs"), "");
    let b = parse("Look at src/main.rs:42, `src/main.rs` and src/none.rs or ../x/y.rs.", Some(&dir));
    expect(
        "file links",
        matches!(b.first(), Some(Block::Text(r)) if r.links.len() == 2 && r.links[0].1.starts_with("file:/") && r.links[0].1.ends_with("/src/main.rs:42") && r.links[1].1.ends_with("/src/main.rs:1")),
    );
    let _ = std::fs::write(dir.join("a.png"), "");
    let _ = std::fs::write(dir.join("b.png"), "");
    let _ = std::fs::write(dir.join("report.html"), "");
    let b = parse(
        "Before and after:\n\n![Before](a.png) ![After](/workspace/b.png)\n\nSee the [report](report.html) and ![inline](a.png) and [gone](none.html).",
        Some(&dir),
    );
    let said = mentions("See [@a.png](a.png) and [@gone.txt](gone.txt) and [not one] here", Some(&dir));
    expect(
        "files named in a message",
        said.text == "See [@a.png] and [@gone.txt] and [not one] here"
            && said.links.len() == 2
            && said.links[0].1.starts_with("file:/")
            && said.links[1].1 == "gone:gone.txt"
            && said.spans.iter().filter(|s| s.1 == CHIP | UNSEEN && s.0.len() == 2).count() == 2
            && said.spans.iter().filter(|s| s.1 & STRIKE != 0).count() == 1,
    );
    // A task's attachment named where the task was before it moved, and a name with spaces.
    let held = dir.join(".agent/tasks/10_in_progress/t/tmp/attachments");
    let _ = std::fs::create_dir_all(&held);
    let _ = std::fs::write(held.join("Shot 2.png"), "");
    let moved = mentions("[@Shot 2.png](.agent/tasks/00_todo/t/tmp/attachments/Shot 2.png) and [@b.png](b.png)", Some(&dir));
    expect(
        // text: a check's label
        "a task's file after the task moved",
        moved.links.len() == 2
            && moved.links[0].1.ends_with("/10_in_progress/t/tmp/attachments/Shot 2.png:1")
            && moved.links[0].0 == (0..13),
    );
    expect("places of named files", chip_ranges("a [@x.png] b [@ c\n] [@y z.md]") == vec![2..10, 20..29]);
    let escaped = parse("\\![One](a.png) \\![Two](b.png)\n\nand \\![inline](a.png) here", Some(&dir));
    expect(
        "escaped pictures",
        matches!(&escaped[..], [Block::Images(shots), Block::Text(r)] if shots.len() == 2 && r.text == "and inline here" && r.links.len() == 1),
    );
    expect(
        "pictures",
        matches!(&b[..], [Block::Text(_), Block::Images(shots), Block::Text(_)] if shots.len() == 2 && shots[0].0 == "Before" && shots[1].1.ends_with("/b.png")),
    );
    let lines = parse(
        "[a](report.html:13) [b](report.html#L15) [c](report.html#L7-L9) [report.html:21](report.html) [`report.html:4:2`](report.html) [e](report.html:3:9)",
        Some(&dir),
    );
    let at: Vec<String> = match lines.first() {
        Some(Block::Text(r)) => r.links.iter().map(|l| l.1.rsplit(':').next().unwrap_or("").to_string()).collect(),
        _ => Vec::new(),
    };
    expect("lines of file links", at == ["13", "15", "7", "21", "4", "3"]);
    expect(
        "links to files",
        matches!(b.last(), Some(Block::Text(r)) if r.text == "See the report and inline and gone." && r.links.len() == 2 && r.links[0].1.ends_with("/report.html:1")),
    );
    let mut b = parse(
        "Task 2026-12-11-test-task is done in `1a804a79` on `atlas`, not atlas-api or xatlas, see [atlas](https://example.com).\n\n```actions\nrun 2026-12-11-test-task\ntask Fix the flaky check\nrm -rf /\n```",
        None,
    );
    let names = [("2026-12-11-test-task".into(), "task:t".into(), false), ("atlas".into(), "fork:f".into(), true)];
    link_names(&mut b, &LinkNames::new(&names));
    let targets: Vec<&str> = match b.first() {
        Some(Block::Text(r)) => r.links.iter().map(|l| l.1.as_str()).collect(),
        _ => Vec::new(),
    };
    expect("names", targets == ["task:t", "commit:1a804a79", "fork:f", "https://example.com"]);
    expect(
        "names keep spans in order",
        matches!(b.first(), Some(Block::Text(r)) if r.spans.windows(2).all(|w| w[0].0.end <= w[1].0.start)),
    );
    let mut dotted = parse("It is in the fork `atlas`. See notes.md too.", None);
    link_names(&mut dotted, &LinkNames::new(&[("atlas".into(), "fork:f".into(), true), ("notes".into(), "task:n".into(), false)]));
    expect(
        "a name before a full stop is a link, one inside a file name is not",
        matches!(dotted.first(), Some(Block::Text(r)) if r.links.len() == 1 && r.links[0].1 == "fork:f"),
    );
    expect(
        "actions",
        matches!(b.last(), Some(Block::Actions(a)) if a.len() == 2 && a[0] == ("run".to_string(), "2026-12-11-test-task".to_string()) && a[1].0 == "task"),
    );
    let b = parse(
        "```ask\nWhich store holds the keys?\n- [ ] Postgres\n- [ ] Redis\n```\n```ask\nWhich one?\n- A\n- B\n```\n```ask\nWhat should the title say?\n```",
        None,
    );
    expect(
        "questions",
        matches!(&b[..], [Block::Ask { multi: true, options, .. }, Block::Ask { multi: false, options: one, .. }, Block::Ask { options: none, question, .. }] if options.len() == 2 && one == &["A", "B"] && none.is_empty() && question == "What should the title say?"),
    );
    let b = parse("```actions\nanswer Test press, no work wanted. Close it.\nanswer --force\n```", None);
    let r = parse(
        "Done.\n\n```review\n#3 fixed a1b2c3d: moved the check\n#4 disagree: the caller holds the lock\n#5 question: error or default?\nnote src/a.rs:12: kept the old name here\n#x nonsense\n```\n",
        None,
    );
    expect(
        // text: a check's label
        "a review's answers",
        matches!(r.last(), Some(Block::Review(l)) if l.len() == 4 && l[0].id == 3 && l[0].kind == crate::model::ReplyKind::Fixed && l[0].commit == "a1b2c3d" && l[1].kind == crate::model::ReplyKind::Disagrees && l[2].kind == crate::model::ReplyKind::Asks && l[3].id == 0 && l[3].place == "src/a.rs:12"),
    );
    let g = parse("```actions\ngroup auth-cleanup 2026-01-05-a 2026-01-06-b\ngroup lonely 2026-01-05-a\nreopen 2026-01-05-a Stop retrying after a 401.\nreopen 2026-01-05-a\nrework quota Verify the signature first.\nrework quota\n```", None);
    expect(
        "offers to group, reopen and rework",
        matches!(&g[..], [Block::Actions(a)] if a.len() == 4 && a[0].0 == "group" && a[1].0 == "group" && a[2] == ("reopen".to_string(), "2026-01-05-a Stop retrying after a 401.".to_string()) && a[3].0 == "rework"),
    );
    let shots = parse("```actions\nscreens 2026-01-05-a ledger/2026-01-06-b\nscreens\n```", None);
    expect(
        "an offer to show screenshots names its tasks in order",
        matches!(&shots[..], [Block::Actions(a)]
            if a.len() == 1 && a[0] == ("screens".to_string(), "2026-01-05-a ledger/2026-01-06-b".to_string())),
    );
    let secret = parse("```actions\nsecret GH_TOKEN\nsecret gh token\nsecret\n```", None);
    expect(
        "an offer of the card of a secret names the secret alone",
        matches!(&secret[..], [Block::Actions(a)] if a.len() == 1 && a[0] == ("secret".to_string(), "GH_TOKEN".to_string())),
    );
    let m = parse("```actions\npromote 2026-01-05-a\npromote\n```", None);
    expect(
        "an offer to move a backlog task to todo names its task",
        matches!(&m[..], [Block::Actions(a)] if a.len() == 1 && a[0] == ("promote".to_string(), "2026-01-05-a".to_string())),
    );
    let preview = parse("```actions\npreview quota\npreview quota --yes\npreview `-p`\npreview\n```", None);
    expect(
        "an offer to preview a fork names the fork alone: no option, no second word",
        matches!(&preview[..], [Block::Actions(a)] if a.len() == 1 && a[0] == ("preview".to_string(), "quota".to_string())),
    );
    let undo = parse("```actions\nundo atlas-api/bd23b4e\nundo\n```", None);
    expect(
        "an offer to undo a landed change names its commit",
        matches!(&undo[..], [Block::Actions(a)] if a.len() == 1 && a[0] == ("undo".to_string(), "atlas-api/bd23b4e".to_string())),
    );
    expect(
        "a fork name keeps a word with a dash after four letters",
        crate::model::fork_name("auth-cleanup") == "auth-cleanup"
            && crate::model::fork_name_from_task("2026-01-05-stop-retrying") == "stop-retrying",
    );
    expect(
        "an offered answer",
        matches!(&b[..], [Block::Actions(a)] if a.len() == 1 && a[0] == ("answer".to_string(), "Test press, no work wanted. Close it.".to_string())),
    );
    // Several questions in one block, told apart by their choices or an empty line.
    let b = parse(
        "```ask\nWhich store?\n- [ ] Postgres\n- [ ] Redis\nRun it now?\n- Yes\n- No\n\nWhat should the title say?\n\nAnd the\nsubtitle?\n```",
        None,
    );
    expect(
        "questions in one block",
        matches!(&b[..], [Block::Ask { multi: true, options: a, .. }, Block::Ask { multi: false, options: b2, question: q2, .. }, Block::Ask { options: c, question: q3, .. }, Block::Ask { question: q4, .. }] if a.len() == 2 && b2 == &["Yes", "No"] && q2 == "Run it now?" && c.is_empty() && q3 == "What should the title say?" && q4 == "And the subtitle?"),
    );
    // A choice can carry the agent's recommendation, which is no part of the choice's text.
    let marked = |text: &str| -> Vec<(Vec<String>, Vec<usize>)> {
        let ask = |b: Block| if let Block::Ask { options, recommended, .. } = b { Some((options, recommended)) } else { None };
        parse(&format!("```ask\n{text}\n```"), None).into_iter().filter_map(ask).collect()
    };
    let of = |options: &[&str], recommended: &[usize]| (options.iter().map(|o| o.to_string()).collect::<Vec<_>>(), recommended.to_vec());
    expect("a recommended choice", marked("Which?\n- A\n- B (recommended)") == [of(&["A", "B"], &[1])]);
    expect("a marker in any letter case, with no space before it", marked("Which?\n- ( ) A(Recommended)  \n- é (RECOMMENDED)\n") == [of(&["A", "é"], &[0])]);
    expect("a marker written more than once", marked("Which?\n- A (recommended) (recommended)\n- B\n- C (Recommended)(recommended)") == [of(&["A", "B", "C"], &[0])]);
    expect("several recommended choices of a question that takes several", marked("Which?\n- [ ] A (recommended)\n- [ ] B\n- [x] C (recommended)") == [of(&["A", "B", "C"], &[0, 2])]);
    expect("each question keeps its own marks", marked("One?\n- A\n- B (recommended)\nTwo?\n- C (recommended)\n- D\n\nWhy?") == [of(&["A", "B"], &[1]), of(&["C", "D"], &[0]), of(&[], &[])]);
    expect("no marker, one inside the text and one alone mark nothing", marked("Which?\n- A\n- The (recommended) one\n- (recommended)\n- Not recommended") == [of(&["A", "The (recommended) one", "(recommended)", "Not recommended"], &[])]);
    // An answer is sent as text and read back as the same answer.
    let sent = vec![
        Answer { question: "Which store?".into(), picks: vec!["Postgres".into(), "Redis".into()], note: "Both, for now.".into() },
        Answer { question: "Run it now?".into(), picks: vec!["Yes".into()], note: String::new() },
        Answer { question: "Title?".into(), picks: Vec::new(), note: "Keys".into() },
    ];
    expect("answers read back", answers(&answer_text(&sent, "")) == Some((sent.clone(), String::new())));
    expect(
        "answers with a message after them",
        answers(&answer_text(&sent, "Also rename the task.\n\nThanks."))
            == Some((sent.clone(), "Also rename the task.\n\nThanks.".to_string())),
    );
    expect("a plain message is no answer", answers("Pictures\nFile links\n\nOk").is_none() && answers("").is_none());
    // A message from before files stood in the text leads with them as tags.
    let old = mentions("what is on this?\n\nAttached files:\n- .agent/tasks/x/tmp/attachments/Shot 1.png", None);
    expect(
        "files listed after an old message",
        old.text.starts_with("[@Shot 1.png]") && old.text.ends_with("what is on this?") && !old.text.contains("Attached files"),
    );
    let _ = std::fs::remove_dir_all(&dir);
    failed
}

#[test]
fn a_page_resolves_links_from_its_folder_and_pictures_within_the_checkout() {
    let dir = std::env::temp_dir().join(format!("coop-page-{}", std::process::id()));
    let root = dir.join("project");
    let docs = root.join("docs");
    std::fs::create_dir_all(&docs).unwrap();
    std::fs::create_dir_all(root.join("assets")).unwrap();
    std::fs::write(docs.join("notes.md"), "").unwrap();
    std::fs::write(root.join("index.md"), "").unwrap();
    std::fs::write(root.join("assets/icon.png"), "").unwrap();
    std::fs::write(dir.join("outside.png"), "").unwrap();
    std::os::unix::fs::symlink(dir.join("outside.png"), root.join("linked.png")).unwrap();
    std::os::unix::fs::symlink(dir.join("outside.png"), docs.join("linked.png")).unwrap();
    let page = |text: &str| parse_page(text, Some(&docs), Some(&root));
    let text = "[notes](notes.md)\n\n![](../assets/icon.png)";
    let blocks = page(text);
    let [Block::Text(links), Block::Images(shots)] = &blocks[..] else { panic!("missing link or picture") };
    assert!(links.links[0].1.ends_with("/docs/notes.md:1"));
    assert_eq!(std::fs::canonicalize(&shots[0].1).unwrap(), root.join("assets/icon.png").canonicalize().unwrap());
    let inline = page("See [index](../index.md) and ![icon](../assets/icon.png) but [outside](../../outside.png)");
    assert!(matches!(&inline[..], [Block::Text(line)] if line.links.len() == 2));
    let outside = page(&format!("See ![link](linked.png) and ![absolute]({})", dir.join("outside.png").display()));
    assert!(matches!(&outside[..], [Block::Text(line)] if line.links.is_empty()));
    for blocks in [page("![](../../outside.png)"), page("![](../linked.png)"), parse(text, Some(&docs))] {
        assert!(!blocks.iter().any(|block| matches!(block, Block::Images(_))));
    }
    std::fs::remove_dir_all(dir).unwrap();
}

#[test]
fn a_mention_inside_a_file_target_is_not_a_second_tag() {
    let message = mentions("[@a]([@b](c)) tail", None);
    assert!(message.text.ends_with(" tail"));
    assert_eq!(message.spans.len(), 3);
}

#[test]
fn math_keeps_money_code_and_unsupported_tex_literal() {
    let example = parse(r"Energy $E = mc^2$ and $x_i$.
$$ f(x) = \frac{1}{\sqrt{2\pi}} e^{-x^2/2} $$
$$
\frac{1}{2}
$$", None);
    assert!(matches!(&example[..], [Block::Text(r), Block::Math { .. }, Block::Math { .. }] if r.text == "Energy E = mc² and xᵢ."));
    for cmd in ["PATH=$HOME/bin:$PATH", "echo $A:${B}", "echo $A/$_B"] {
        assert!(matches!(&parse(cmd, None)[..], [Block::Text(r)] if r.text == cmd));
    }
    let text = r"Pay $5 or $10. Kept `$x^2$` and \$4, $\unknown{x_y}$.";
    let [Block::Text(r)] = &parse(text, None)[..] else { panic!() };
    assert_eq!(r.text, r"Pay $5 or $10. Kept $x^2$ and $4, $\unknown{x_y}$.");
    for raw in [r"$$ \broken{a_b} $$", r"$$ \frac{x} $$", "$$ {a $$", "$$ {{ {{{{ {{{{ {{{{ x $$"] {
        assert!(matches!(&parse(raw, None)[..], [Block::Text(r)] if r.text == raw));
    }
}

#[test]
fn callouts_preserve_inline_markup_and_quote_depth() {
    for name in ["Note", "Tip", "Warning", "Important", "Caution"] {
        for join in [" ", "\n> "] {
            let input = format!("> [!{}]{join}**Read** `this`", name.to_uppercase());
            assert!(matches!(&parse(&input, None)[..], [Block::Quote { alert: Some(kind), body, depth: 1 }]
                if *kind == name && body.text == "Read this" && body.spans == [(0..4, BOLD), (5..9, MONO)]));
        }
    }
    let fenced = parse("> ~~~\n> > literal\n> [!NOTE] code\n> ~~~", None);
    assert!(matches!(&fenced[..], [Block::Quote { body, .. }] if body.text == "> literal\n[!NOTE] code"));
    let b = parse("> [!OTHER] keep\n> > nested\n> back\n> [!TIP] hello\n> [!NOTE] next", None);
    assert!(matches!(&b[..], [
        Block::Quote { alert: None, body, depth: 1 }, Block::Quote { depth: 2, .. }, Block::Quote { depth: 1, .. },
        Block::Quote { alert: Some("Tip"), .. }, Block::Quote { alert: Some("Note"), .. }
    ] if body.text == "[!OTHER] keep"));
}

#[cfg(test)]
mod link_tests {
    use super::*;

    #[test]
    fn adjacent_links_keep_existing_styles_and_reject_overlaps() {
        let mut r = Rich { text: "abcdef".into(), spans: vec![(2..5, MONO)], links: Vec::new() };
        assert!(!r.link(1..3, "crosses"));
        assert!(r.link(3..5, "right"));
        assert!(r.link(0..2, "left"));
        assert!(r.link(2..3, "middle"));
        assert!(!r.link(1..4, "overlaps"));
        assert_eq!(r.spans, [(0..2, LINK), (2..3, MONO | LINK), (3..5, MONO | LINK)]);
    }

    #[test]
    fn an_ask_block_is_found_with_either_fence_and_in_any_case() {
        for text in ["```ask\nA?\n```", "~~~ask\nA?\n~~~", "Before\n  ~~~ASK\nA?\n  ~~~", "``` Ask\nA?\n```"] {
            assert!(has_ask(text), "{text}");
            assert!(parse(text, None).iter().any(|b| matches!(b, Block::Ask { .. })), "{text}");
        }
        for text in ["```asked\nA?\n```", "ask\nA?", "```rust\nask\n```"] {
            assert!(!has_ask(text), "{text}");
        }
    }

    /// The linking it replaced: one search per name over each text.
    fn link_by_search(blocks: &mut [Block], names: &[(String, String, bool)]) {
        let mut mark = |rich: &mut Rich| {
            for (name, target, code_only) in names.iter().filter(|n| n.0.len() >= 3) {
                let mut from = 0;
                while let Some(found) = rich.text[from..].find(name.as_str()) {
                    let (start, end) = (from + found, from + found + name.len());
                    from = end;
                    let mut after = rich.text[end..].chars();
                    let ends = match after.next() {
                        Some('.') => !after.next().is_some_and(|c| c.is_alphanumeric()),
                        Some(c) => !part_of_name(c),
                        None => true,
                    };
                    let alone = !rich.text[..start].chars().next_back().is_some_and(part_of_name) && ends;
                    let as_code = rich.spans.iter().any(|(r, kind)| kind & MONO != 0 && r.start <= start && end <= r.end);
                    if alone && (as_code || !code_only) {
                        rich.link(start..end, target);
                    }
                }
            }
            let ids: Vec<Range<usize>> = rich
                .spans
                .iter()
                .filter(|(r, kind)| kind & MONO != 0 && is_commit(&rich.text[r.clone()]))
                .map(|(r, _)| r.clone())
                .collect();
            for range in ids {
                let target = format!("commit:{}", &rich.text[range.clone()]);
                rich.link(range, &target);
            }
        };
        for block in blocks {
            match block {
                Block::Text(rich) | Block::Heading(_, rich) | Block::Quote { body: rich, .. } => mark(rich),
                Block::Checks(items) => items.iter_mut().for_each(|(_, rich)| mark(rich)),
                Block::Table { head, rows, .. } => head.iter_mut().chain(rows.iter_mut().flatten()).for_each(&mut mark),
                _ => {}
            }
        }
    }

    /// 300 tasks, 30 forks named only as code, and commit ids, with names inside longer names.
    fn names() -> Vec<(String, String, bool)> {
        let mut names: Vec<(String, String, bool)> =
            (0..300).map(|n| (format!("2026-12-{:02}-task-{n}", n % 28 + 1), format!("task:{n}"), false)).collect();
        names.extend((0..30).map(|n| (format!("fork{n}"), format!("fork:{n}"), true)));
        names.extend((0..30).map(|n| (format!("{n:07}"), format!("commit:{n}"), false)));
        names.push(("2026-12-02-task-1".into(), "task:again".into(), false));
        names.push(("notes.md".into(), "task:notes".into(), false));
        names.push(("notes".into(), "task:n".into(), false));
        names
    }

    #[test]
    fn a_name_only_as_code_leaves_plain_text_to_a_later_name() {
        // Either order: a fork's name only as code, a task with the same name anywhere.
        let fork = ("atlas".to_string(), "fork:f".to_string(), true);
        let task = ("atlas".to_string(), "task:a".to_string(), false);
        for names in [vec![fork.clone(), task.clone()], vec![task.clone(), fork.clone()], vec![fork.clone(), fork.clone(), task.clone()]] {
            let plain = parse("See atlas and `atlas`.", None);
            let mut searched = plain.clone();
            link_by_search(&mut searched, &names);
            let mut passed = plain.clone();
            link_names(&mut passed, &LinkNames::new(&names));
            assert_eq!(passed, searched);
        }
        let mut b = parse("See atlas and `atlas`.", None);
        link_names(&mut b, &LinkNames::new(&[fork, task]));
        let targets: Vec<&str> = match b.first() {
            Some(Block::Text(r)) => r.links.iter().map(|l| l.1.as_str()).collect(),
            _ => Vec::new(),
        };
        assert_eq!(targets, ["task:a", "fork:f"]);
    }

    fn message() -> String {
        let mut text = String::new();
        for n in 0..300 {
            let (day, fork) = (n % 28 + 1, n % 30);
            text.push_str(&format!(
                "Task 2026-12-{day:02}-task-{n} is done in `fork{fork}`, not fork{fork} or xfork{fork}, see notes.md and notes. \
                 Also 2026-12-{day:02}-task-{n}.md, 2026-12-{day:02}-task-{n}.. and {:07}, `abc1234`.\n\n\
                 - [ ] `2026-12-02-task-1`/fork3 and _fork4_ ok.\n\n| a | b |\n|--|--|\n| fork5 | `fork6` |\n\n",
                n % 40
            ));
        }
        text
    }

    #[test]
    fn one_pass_links_what_a_search_per_name_linked() {
        let names = names();
        let plain = parse(&message(), None);
        let mut searched = plain.clone();
        link_by_search(&mut searched, &names);
        let mut passed = plain.clone();
        link_names(&mut passed, &LinkNames::new(&names));
        assert!(searched.iter().any(|b| matches!(b, Block::Text(r) if r.links.len() > 3)));
        assert_eq!(passed, searched);
    }

    #[test]
    #[ignore = "a measurement: cargo test link_cost -- --ignored --nocapture"]
    fn link_cost() {
        let names = names();
        let plain = parse(&message(), None);
        let start = std::time::Instant::now();
        link_by_search(&mut plain.clone(), &names);
        let searched = start.elapsed();
        let index = LinkNames::new(&names);
        let start = std::time::Instant::now();
        link_names(&mut plain.clone(), &index);
        let (count, bytes, passed) = (names.len(), message().len(), start.elapsed());
        println!("{count} names over {bytes} bytes: a search per name {searched:?}, one pass {passed:?}");
    }

    #[test]
    fn a_file_made_after_a_parse_links_in_the_next() {
        let dir = std::env::temp_dir().join(format!("coop-gui-files-{}", std::process::id()));
        std::fs::create_dir_all(dir.join("src")).unwrap();
        let text = "See src/new.rs and src/new.rs:4.";
        let links = |b: &[Block]| match b.first() {
            Some(Block::Text(r)) => r.links.len(),
            _ => 0,
        };
        assert_eq!(links(&parse(text, Some(&dir))), 0);
        std::fs::write(dir.join("src/new.rs"), "fn main() {}\n").unwrap();
        assert_eq!(links(&parse(text, Some(&dir))), 2);
        // Nothing is kept between parses.
        assert!(FILES.with_borrow(|seen| seen.is_none()));
        std::fs::remove_dir_all(&dir).unwrap();
    }

    #[test]
    fn a_bare_name_links_in_a_folder_the_message_names_and_never_outside_the_project() {
        let root = std::env::temp_dir().join(format!("coop-gui-named-{}", std::process::id()));
        let dir = root.join("project");
        std::fs::create_dir_all(dir.join("docs/shots")).unwrap();
        std::fs::write(dir.join("docs/shots/board.png"), "p").unwrap();
        std::fs::write(dir.join("docs/shots/design.md"), "d").unwrap();
        std::fs::write(root.join("secret.txt"), "s").unwrap();
        let targets = |text: &str| -> Vec<String> {
            parse(text, Some(&dir))
                .iter()
                .flat_map(|b| match b {
                    Block::Text(r) => r.links.iter().map(|l| l.1.clone()).collect::<Vec<_>>(),
                    _ => Vec::new(),
                })
                .collect()
        };
        // Named after its folder, as an agent lists what it saved.
        let found = targets("Saved in docs/shots/ here: board.png and `design.md`, not missing.png.");
        assert_eq!(found.len(), 2, "{found:?}");
        assert!(found[0].ends_with("docs/shots/board.png:1") && found[1].ends_with("docs/shots/design.md:1"), "{found:?}");
        assert_eq!(targets("Saved in docs/shots/\n\n> quote\n\nSee board.png."), [found[0].clone()]);
        // With no folder named, a bare name that is not in the project folder itself is plain text.
        assert!(targets("See board.png.").is_empty());
        // A link in the project that leads out of it does not open, by its own path or by a folder's.
        std::os::unix::fs::symlink(root.join("secret.txt"), dir.join("docs/shots/leak.txt")).unwrap();
        std::os::unix::fs::symlink(&root, dir.join("docs/out")).unwrap();
        assert!(targets("Read docs/shots/leak.txt, and in docs/shots/ the file leak.txt.").is_empty());
        assert!(targets("In docs/out/ see secret.txt, or docs/out/secret.txt.").is_empty());
        assert!(FOLDERS.with_borrow(Vec::is_empty));
        std::fs::remove_dir_all(&root).unwrap();
    }

    /// The one line of text a message draws, and the targets of its links.
    fn drawn(text: &str) -> (String, Vec<String>) {
        match &parse(text, None)[..] {
            [Block::Text(r)] => (r.text.clone(), r.links.iter().map(|l| l.1.clone()).collect()),
            other => panic!("{other:?}"),
        }
    }

    #[test]
    fn a_label_that_names_another_host_shows_the_real_one() {
        // The label is an address or a host name, and the link opens another.
        assert_eq!(drawn("[https://github.com/login](https://evil.example/login)").0, "https://github.com/login (evil.example)");
        assert_eq!(drawn("Sign in at [github.com](https://evil.example/a?b#c) now.").0, "Sign in at github.com (evil.example) now.");
        assert_eq!(drawn("[**docs.github.com/en**](http://203.0.113.7:8080/)").0, "docs.github.com/en (203.0.113.7)");
        assert_eq!(drawn("[open 10.0.0.1](https://evil.example)").0, "open 10.0.0.1 (evil.example)");
        assert_eq!(drawn("[good.example.](https://good.example.evil.example/)").0, "good.example. (good.example.evil.example)");
        // The part before the `@` is a sign-in name, not the host; a backslash ends the host as a slash does.
        assert_eq!(drawn("[good.example](https://good.example@evil.example/)").0, "good.example (evil.example)");
        assert_eq!(drawn("[evil.example](https://good.example\\@evil.example/)").0, "evil.example (good.example)");
        // The note is muted and is not part of the link.
        let blocks = parse("[github.com](https://evil.example)", None);
        let [Block::Text(r)] = &blocks[..] else { panic!("{blocks:?}") };
        assert_eq!(r.links, vec![(0..10, "https://evil.example".to_string())]);
        assert_eq!(r.spans, vec![(0..10, LINK), (10..25, DIM)]);
        // The same host, as written or with `www.`, any case, a port or a path: nothing is added.
        for same in [
            "[github.com](https://github.com/a/b)",
            "[GitHub.com](https://github.com)",
            "[https://github.com/a](https://github.com/b)",
            "[www.github.com](https://github.com)",
            "[github.com](https://www.github.com)",
            "[github.com:8443/x](https://github.com:8443/x)",
            "[http://localhost:3000](http://localhost:3000/)",
            "[http://[::1]:8080/](http://[::1]:8080/)",
            "<https://example.com/a>",
            "See https://example.com/x. Done",
        ] {
            let (text, links) = drawn(same);
            assert!(!text.contains(" (") && links.len() == 1, "{same}: {text}");
        }
        // Plain words are left as they are, whatever they open.
        for plain in ["[the docs](https://evil.example)", "[Read more…](https://evil.example/x)", "[v1.2.3 notes, e.g. this](https://evil.example)", "[mail us](mailto:a@evil.example)"] {
            let (text, links) = drawn(plain);
            assert!(!text.contains('(') && links.len() == 1, "{plain}: {text}");
        }
    }

    #[test]
    fn a_host_is_found_wherever_it_sits_in_a_label() {
        // No space sets the host apart: a colon, a bar, an arrow, a bracket.
        assert_eq!(drawn("[Login:github.com](https://evil.example)").0, "Login:github.com (evil.example)");
        assert_eq!(drawn("[github.com|docs](https://evil.example)").0, "github.com|docs (evil.example)");
        assert_eq!(drawn("[github.com\u{203a}login](https://evil.example)").0, "github.com\u{203a}login (evil.example)");
        assert_eq!(drawn("[\u{2192}github.com\u{2190}](https://evil.example)").0, "\u{2192}github.com\u{2190} (evil.example)");
        assert_eq!(drawn("[Sign in (github.com)](https://evil.example)").0, "Sign in (github.com) (evil.example)");
        assert_eq!(drawn("[user@github.com](https://evil.example)").0, "user@github.com (evil.example)");
        // The full stops of other scripts read as dots, as a browser reads them in a host.
        for dot in ['\u{3002}', '\u{ff0e}', '\u{ff61}', '\u{2024}'] {
            let label = format!("github{dot}com");
            assert_eq!(drawn(&format!("[{label}](https://evil.example)")).0, format!("{label} (evil.example)"));
            assert_eq!(drawn(&format!("[{label}](https://github.com/x)")).0, label);
        }
        // An address without a dot counts after its `://`.
        assert_eq!(drawn("[http://localhost:3000](https://evil.example)").0, "http://localhost:3000 (evil.example)");
        assert_eq!(label_hosts("see https://a.example/b.example?c=d.example#e.example"), [("a.example".to_string(), "a.example".to_string())]);
    }

    #[test]
    fn an_ordinary_label_gets_no_host() {
        for plain in [
            // A file's name, on a link that opens that file.
            "[main.rs](https://github.com/o/r/blob/main/src/main.rs)",
            "[README.md](https://github.com/o/r/blob/main/README.md)",
            "[`setup.py`](https://github.com/o/r/blob/main/setup.py#L10)",
            "[build.sh](https://example.com/raw/build.sh?ref=main)",
            // A name that ends as only files do, a version, a call.
            "[Next.js](https://nextjs.org)",
            "[package.json](https://github.com/o/r)",
            "[v1.2](https://example.com/releases)",
            "[1.2.3](https://example.com/releases)",
            "[foo.bar()](https://docs.example.com/foo)",
            "[Node.js 22 docs](https://nodejs.org/docs)",
            // The link opens a part of the site the label names.
            "[example.com docs](https://docs.example.com)",
            "[github.com](https://gist.github.com/x)",
            "[www.example.com](https://api.example.com)",
            // A path after the host is not another host.
            "[github.com/o/r/README.md](https://github.com/o/r/README.md)",
            "[https://example.com/a.b/c.de?x=y.zz](https://example.com/a.b/c.de?x=y.zz)",
        ] {
            let (text, links) = drawn(plain);
            assert!(!text.contains(" (") && links.len() == 1, "{plain}: {text}");
        }
        // A file's name on a link that opens no such file may be a host: the real one shows.
        assert_eq!(drawn("[main.rs](https://evil.example/)").0, "main.rs (evil.example)");
        assert_eq!(drawn("[README.md](https://evil.example/other.md)").0, "README.md (evil.example)");
        // The site the label names is not a part of the one that opens.
        assert_eq!(drawn("[docs.example.com](https://example.com)").0, "docs.example.com (example.com)");
        assert_eq!(drawn("[example.com](https://example.com.evil.example)").0, "example.com (example.com.evil.example)");
        assert_eq!(drawn("[example.com](https://notexample.com)").0, "example.com (notexample.com)");
        // Only the same name as the opened file passes, not any path that holds it.
        assert_eq!(drawn("[paypal.me](https://evil.example/paypal.me)").0, "paypal.me (evil.example)");
    }

    #[test]
    fn a_host_in_other_letters_shows_in_ascii() {
        // Cyrillic "а" in "аpple.com": the label reads as apple.com, and the host that opens is not.
        assert_eq!(drawn("[\u{430}pple.com](https://\u{430}pple.com/id)").0, "\u{430}pple.com (xn--pple-43d.com)");
        assert_eq!(drawn("[apple.com](https://\u{430}pple.com/id)").0, "apple.com (xn--pple-43d.com)");
        assert_eq!(drawn("Go to https://\u{430}pple.com/id now").0, "Go to https://\u{430}pple.com/id (xn--pple-43d.com) now");
        assert_eq!(drawn("<https://\u{430}pple.com>").0, "https://\u{430}pple.com (xn--pple-43d.com)");
        // Written in ASCII already, the label is what opens.
        assert_eq!(drawn("[xn--pple-43d.com](https://xn--pple-43d.com/)").0, "xn--pple-43d.com");
        assert_eq!(drawn("[apple.com](https://xn--pple-43d.com/)").0, "apple.com (xn--pple-43d.com)");
        // A host with an escaped letter is the host the browser decodes.
        assert_eq!(web_host("https://ex%61mple.com/").as_deref(), Some("example.com"));
        assert_eq!(web_host("https://EXAMPLE.com./a").as_deref(), Some("example.com"));
        assert_eq!(web_host("https://m\u{fc}nchen.de").as_deref(), Some("xn--mnchen-3ya.de"));
        assert_eq!(web_host("mailto:a@example.com"), None);
    }

    #[test]
    fn a_label_that_names_another_file_shows_the_real_one() {
        let dir = std::env::temp_dir().join(format!("coop-gui-label-{}", std::process::id()));
        std::fs::create_dir_all(dir.join("out")).unwrap();
        for file in [".envrc", "README.md", "out/x.html", "out/task.md"] {
            std::fs::write(dir.join(file), "").unwrap();
        }
        let shown = |text: &str| match &parse(text, Some(&dir))[..] {
            [Block::Text(r)] => (r.text.clone(), r.links.len()),
            other => panic!("{other:?}"),
        };
        // The label is a file's name or a path, and the link opens a file of another name.
        assert_eq!(shown("[README.md](.envrc)"), ("README.md (.envrc)".to_string(), 1));
        assert_eq!(shown("Read [`notes.md`](out/x.html) now.").0, "Read notes.md (x.html) now.");
        assert_eq!(shown("[the docs/guide.md page](out/x.html)").0, "the docs/guide.md page (out/x.html)");
        assert_eq!(shown("[https://example.com/report.html](out/x.html)").0, "https://example.com/report.html (out/x.html)");
        // A path that names another place is another file, whatever its last part is.
        assert_eq!(shown("[.github/workflows/task.md](out/task.md)").0, ".github/workflows/task.md (out/task.md)");
        assert_eq!(shown("[docs/README.md:4](README.md)").0, "docs/README.md:4 (README.md)");
        // The real name is muted and no part of the link.
        let blocks = parse("[README.md](.envrc)", Some(&dir));
        let [Block::Text(r)] = &blocks[..] else { panic!("{blocks:?}") };
        assert_eq!(&r.text[r.links[0].0.clone()], "README.md");
        assert!(r.spans.iter().any(|(range, flags)| &r.text[range.clone()] == " (.envrc)" && flags & DIM != 0 && flags & LINK == 0), "{:?}", r.spans);
        // A label in plain words, and one that names the file the link opens, get nothing added.
        // Neither do words that only look like a file: a short form, two words with a slash, a
        // version, an address with no file at its end.
        for same in [
            "[the report](out/x.html)",
            "[x.html](out/x.html)",
            "[out/x.html](out/x.html)",
            "[./out/x.html](out/x.html)",
            "[task.md:13](out/task.md)",
            "[readme.md](README.md)",
            "[see README.md](README.md)",
            "[version 1.2](README.md)",
            "[e.g. this](README.md)",
            "[i.e. the and/or case](README.md)",
            "[input/output notes](README.md)",
            "[https://example.com/report](out/x.html)",
        ] {
            let (text, links) = shown(same);
            assert!(!text.contains('(') && links == 1, "{same}: {text}");
        }
        std::fs::remove_dir_all(&dir).unwrap();
    }

    #[test]
    fn a_hidden_character_in_a_label_shows_as_its_code() {
        // U+202E turns what follows around: "\u{202e}moc.elpmaxe.live" would read as "evil.example.com".
        let (text, links) = drawn("[good.example/\u{202e}moc.live](https://evil.example/)");
        assert_eq!(text, "good.example/<U+202E>moc.live (evil.example)");
        assert_eq!(links, ["https://evil.example/"]);
        // In plain words too the code shows, with the host: the label cannot be read as written.
        assert_eq!(drawn("[the\u{200b} docs](https://example.com)").0, "the<U+200B> docs (example.com)");
        assert_eq!(drawn("[\u{202e}moc.elpmaxe](https://example.com)").0, "<U+202E>moc.elpmaxe (example.com)");
        assert!(!drawn("[a\u{202e}b](https://example.com) and https://example.com/\u{200f}x").0.chars().any(crate::model::hidden_char));
    }

    #[test]
    fn only_an_address_a_browser_reads_one_way_is_a_link() {
        assert!(drawn("[x](https://)").1.is_empty());
        assert!(drawn("[x](javascript:alert(1))").1.is_empty());
        assert!(drawn("[x](file:///etc/passwd)").1.is_empty());
        assert!(drawn("[x](HTTPS://example.com)").1.is_empty());
        // What opens is the address as the browser reads it.
        assert_eq!(web_address("https://good.example\\@evil.example/").unwrap().as_str(), "https://good.example/@evil.example/");
        assert_eq!(web_address("https://user:pw@\u{430}pple.com/a b").unwrap().host_str(), Some("xn--pple-43d.com"));
        assert!(web_address("ftp://example.com").is_none() && web_address("https://").is_none());
    }
}
