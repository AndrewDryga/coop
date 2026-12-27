//! Text search across what the app already shows a person: task files, saved conversations,
//! review notes, commit messages and the text files of a checkout.
//!
//! A bounded in-memory filter can skip unchanged files that cannot match. Every hit
//! comes from a fresh read, and the filter never stores the text. Task files and
//! conversations are opened relative to checked folders without following links.
//! Git searches the checkout, excluding ignored, hidden and credential-like paths.

use rustix::fs::{Mode, OFlags, open, openat};
use std::borrow::Cow;
use std::collections::HashMap;
use std::fs::File;
use std::ops::Range;
use std::os::unix::fs::MetadataExt;
use std::path::{Path, PathBuf};
use std::sync::atomic::{AtomicBool, Ordering};
use std::time::{Duration, Instant, SystemTime, UNIX_EPOCH};

/// The rows one source shows at most. Past them a line counts the rest.
pub const PER_SOURCE: usize = 12;

/// The largest file read from a task's folder, and the largest saved conversation.
const MOST_TASK_FILE: u64 = 512 * 1024;
const MOST_THREAD_FILE: u64 = 16 * 1024 * 1024;

/// How long Git may take on one checkout before its part of the answer is given up.
const GIT_WAIT: std::time::Duration = std::time::Duration::from_secs(4);

/// The longest text shown around a match.
const SNIPPET: usize = 150;

#[derive(Clone, Copy, PartialEq, Eq, Debug, PartialOrd, Ord, Hash)]
pub enum Source {
    Tasks,
    Chats,
    Notes,
    Commits,
    Code,
}

impl Source {
    pub const ALL: [Source; 5] = [Source::Tasks, Source::Chats, Source::Notes, Source::Commits, Source::Code];

    pub fn title(self) -> &'static str {
        match self {
            Source::Tasks => "Tasks",
            Source::Chats => "Conversations",
            Source::Notes => "Review notes",
            Source::Commits => "Commits",
            Source::Code => "Files",
        }
    }

    /// The word after `in:` that narrows a search to this source.
    pub fn word(self) -> &'static str {
        match self {
            Source::Tasks => "tasks",
            Source::Chats => "chats",
            Source::Notes => "notes",
            Source::Commits => "commits",
            Source::Code => "files",
        }
    }
}

/// What was asked: every term must be in one document (a task file, a message, a note, a commit
/// message, a file). A quoted phrase is one term. Terms are in lower case.
#[derive(Clone, PartialEq, Debug, Default)]
pub struct Query {
    pub terms: Vec<String>,
    /// Empty for every source.
    pub sources: Vec<Source>,
    /// A part of a project's name, in lower case.
    pub project: Option<String>,
}

impl Query {
    pub fn matches_project(&self, name: &str) -> bool {
        self.project.as_ref().is_none_or(|want| name.to_lowercase().contains(want))
    }

    pub fn wants(&self, source: Source) -> bool {
        self.sources.is_empty() || self.sources.contains(&source)
    }
}

/// Reads what was typed: words, "quoted phrases", `in:tasks` (chats, notes, commits, files) and
/// `project:name`. A term of one character is too short to search for.
pub fn parse(typed: &str) -> Query {
    let mut query = Query::default();
    let mut rest = typed.trim();
    while !rest.is_empty() {
        let (word, after) = if let Some(quoted) = rest.strip_prefix('"') {
            match quoted.split_once('"') {
                Some((phrase, after)) => (phrase, after),
                None => (quoted, ""),
            }
        } else {
            rest.split_once(char::is_whitespace).unwrap_or((rest, ""))
        };
        let quoted = rest.starts_with('"');
        rest = after.trim_start();
        let lower = word.trim().to_lowercase();
        if !quoted && let Some(source) = lower.strip_prefix("in:") {
            if let Some(found) = Source::ALL.into_iter().find(|s| s.word() == source) {
                if !query.sources.contains(&found) {
                    query.sources.push(found);
                }
                continue;
            }
        }
        if !quoted && let Some(name) = lower.strip_prefix("project:") {
            query.project = Some(name.to_string()).filter(|n| !n.is_empty());
            continue;
        }
        if lower.chars().count() >= 2 && !query.terms.contains(&lower) {
            query.terms.push(lower);
        }
    }
    query
}

/// A task as the app lists it now: only these are searched, so a removed task is not found.
#[derive(Debug)]
pub struct TaskAt {
    pub id: String,
    pub title: String,
    /// "Todo", "Done" and so on.
    pub state: String,
    /// The task's folder, or its task.md.
    pub path: String,
}

/// A project to search: its name, its checkout's folder, and what it lists now.
#[derive(Debug, Default)]
pub struct Where {
    pub name: String,
    pub dir: String,
    pub tasks: Vec<TaskAt>,
    pub forks: Vec<String>,
}

/// A review note as the app holds it.
#[derive(Clone, Debug)]
pub struct Note {
    pub project: String,
    pub fork: String,
    /// The file and line it is on.
    pub at: String,
    pub text: String,
}

/// Where a hit opens.
#[derive(Clone, PartialEq, Debug)]
pub enum Place {
    Task { project: String, id: String },
    /// A task's conversation. `at` is the message the words are in: see `Said`.
    TaskChat { project: String, id: String, at: Option<Said> },
    ProjectChat { project: String, at: Option<Said> },
    ForkChat { project: String, fork: String, at: Option<Said> },
    Fork { project: String, fork: String },
    Commit { project: String, sha: String },
    File { dir: String, path: String, line: u32 },
}

/// One message of a saved conversation: where it was in the file and a mark of its text, so
/// the conversation can be opened at it and a message that changed since is not mistaken for it.
pub type Said = (usize, u64);

/// The mark of a message's text, for `Said`.
pub fn text_mark(text: &str) -> u64 {
    text.bytes().fold(0xcbf29ce484222325u64, |h, b| (h ^ b as u64).wrapping_mul(0x100000001b3))
}

impl Place {
    fn at(self, said: Said) -> Place {
        match self {
            Place::TaskChat { project, id, .. } => Place::TaskChat { project, id, at: Some(said) },
            Place::ProjectChat { project, .. } => Place::ProjectChat { project, at: Some(said) },
            Place::ForkChat { project, fork, .. } => Place::ForkChat { project, fork, at: Some(said) },
            other => other,
        }
    }
}

#[derive(Clone, PartialEq, Debug)]
pub struct Hit {
    pub source: Source,
    pub project: String,
    /// What it is in: a task's title, "Super Agent", a commit's subject, a file's path.
    pub title: String,
    /// Which part: "decision.md", "You", "line 12", a date.
    pub part: String,
    pub snippet: String,
    /// The first term's place in `snippet`.
    pub mark: Range<usize>,
    pub place: Place,
}

#[derive(Clone, PartialEq, Debug, Default)]
pub struct Found {
    pub hits: Vec<Hit>,
    /// How many more each source had than it shows.
    pub more: Vec<(Source, usize)>,
    /// What could not be searched, in words for the person.
    pub notes: Vec<String>,
}

/// Where `needle` (lower case) starts in `hay`, whatever the case of `hay`.
fn find_ci(hay: &str, needle: &str) -> Option<usize> {
    if needle.is_empty() || needle.len() > hay.len() {
        return None;
    }
    if needle.is_ascii() {
        let (h, n) = (hay.as_bytes(), needle.as_bytes());
        return (0..=h.len() - n.len()).find(|&i| h[i].to_ascii_lowercase() == n[0] && h[i..i + n.len()].eq_ignore_ascii_case(n));
    }
    // Lower case can change a character's length, and make two characters of one: find the term
    // in a lowered copy, then walk the original until its lowered length reaches that place.
    let lowered = hay.to_lowercase();
    let at = lowered.find(needle)?;
    let mut passed = 0;
    for (i, c) in hay.char_indices() {
        if passed >= at {
            return Some(i);
        }
        passed += c.to_lowercase().map(char::len_utf8).sum::<usize>();
    }
    None
}

fn has_all(text: &str, terms: &[String]) -> bool {
    terms.iter().all(|t| find_ci(text, t).is_some())
}

/// The text around the first term of `terms` found in `text`, on one line, and the term's place
/// in it.
pub fn snippet(text: &str, terms: &[String]) -> (String, Range<usize>) {
    let Some((at, len)) = terms.iter().filter_map(|t| find_ci(text, t).map(|at| (at, t.len()))).min() else {
        let cut: String = text.chars().take(SNIPPET).collect();
        return (cut.split_whitespace().collect::<Vec<_>>().join(" "), 0..0);
    };
    // The match may differ in length from the term when case changed a character's size.
    let end = (at + len).min(text.len());
    let end = (end..=text.len()).find(|&i| text.is_char_boundary(i)).unwrap_or(text.len());
    let line_start = text[..at].rfind('\n').map_or(0, |i| i + 1);
    let line_end = text[end..].find('\n').map_or(text.len(), |i| end + i);
    let mut start = line_start.max(at.saturating_sub(SNIPPET / 3));
    while !text.is_char_boundary(start) {
        start += 1;
    }
    let mut stop = line_end.min(start + SNIPPET).max(end);
    while !text.is_char_boundary(stop) {
        stop -= 1;
    }
    let clean = |part: &str| part.chars().map(|c| if c.is_control() || reorders(c) { ' ' } else { c }).collect::<String>();
    let (before, hit, after) = (clean(&text[start..at]), clean(&text[at..end]), clean(&text[end..stop]));
    let before = before.trim_start();
    let lead = if start > line_start { "…" } else { "" };
    let tail = if stop < line_end { "…" } else { "" };
    let from = lead.len() + before.len();
    (format!("{lead}{before}{hit}{}{tail}", after.trim_end()), from..from + hit.len())
}

/// Whether a character changes the order text is drawn in, so a row could read as other words.
fn reorders(c: char) -> bool {
    matches!(c, '\u{202A}'..='\u{202E}' | '\u{2066}'..='\u{2069}' | '\u{200E}' | '\u{200F}')
}

#[derive(Hash, Eq, PartialEq)]
struct Stamp {
    source: Source,
    file: (u64, u64),
    size: u64,
    modified: (i64, i64),
    changed: (i64, i64),
}

impl Stamp {
    fn of(source: Source, m: &std::fs::Metadata) -> Self {
        Self {
            source,
            file: (m.dev(), m.ino()),
            size: m.len(),
            modified: (m.mtime(), m.mtime_nsec()),
            changed: (m.ctime(), m.ctime_nsec()),
        }
    }
}

// The bits describe three consecutive ASCII bytes, ignoring case. A collision
// only costs a read. Short and Unicode terms always use the exact matcher.
struct Filter([u64; 64]);

impl Filter {
    fn bits(text: &str) -> impl Iterator<Item = (usize, u64)> + '_ {
        text.as_bytes().windows(3).map(|w| {
            let key = u32::from_le_bytes([w[0], w[1], w[2], 0]) | 0x202020;
            let bit = key.wrapping_mul(0x9e3779b1) >> 20;
            ((bit / 64) as usize, 1 << (bit % 64))
        })
    }

    fn add(&mut self, text: &str) {
        for (i, bit) in Self::bits(text) {
            self.0[i] |= bit;
        }
    }

    fn excludes(&self, terms: &[String]) -> bool {
        terms.iter().any(|term| term.is_ascii() && Self::bits(term).any(|(i, bit)| self.0[i] & bit == 0))
    }
}

// At most 8 MiB of filters. A full table costs extra reads, never missing hits.
const INDEX_FILES: usize = 16_384;

#[derive(Default)]
pub struct Index {
    files: HashMap<Stamp, Box<Filter>>,
    started: Option<Instant>,
}

impl Index {
    fn begin(&mut self) {
        let start = self.started.get_or_insert_with(Instant::now);
        if start.elapsed() >= Duration::from_secs(300) {
            self.files.clear();
            *start = Instant::now();
        }
    }

    /// Only a real file, bounded and checked through its open handle. Even
    /// a warm search opens today's name. Cache only a stable, complete read.
    fn read(&self, dir: &File, name: &str, source: Source, terms: &[String]) -> std::io::Result<Option<(Vec<u8>, Option<Stamp>)>> {
        use std::io::{ErrorKind, Read as _};
        let most = if source == Source::Chats { MOST_THREAD_FILE } else { MOST_TASK_FILE };
        let flags = OFlags::RDONLY | OFlags::CLOEXEC | OFlags::NOFOLLOW | OFlags::NONBLOCK;
        let handle = File::from(openat(dir, name, flags, Mode::empty())?);
        let meta = handle.metadata()?;
        if !meta.is_file() {
            return Err(ErrorKind::InvalidInput.into());
        }
        if meta.len() > most {
            return Err(ErrorKind::FileTooLarge.into());
        }
        let stamp = Stamp::of(source, &meta);
        let known = self.files.get(&stamp);
        if known.is_some_and(|filter| filter.excludes(terms)) {
            return Ok(None);
        }
        let mut data = Vec::with_capacity(meta.len() as usize + 1);
        (&handle).take(most + 1).read_to_end(&mut data)?;
        if data.len() as u64 > most {
            return Err(ErrorKind::FileTooLarge.into());
        }
        // Two writes within one tick can share both times on a coarse filesystem.
        let now = SystemTime::now().duration_since(UNIX_EPOCH).unwrap_or_default();
        let remember = known.is_none()
            && self.files.len() < INDEX_FILES
            && now.as_secs() as i64 > meta.ctime().max(meta.mtime()).saturating_add(2)
            && data.len() as u64 == meta.len()
            && handle.metadata().is_ok_and(|after| Stamp::of(source, &after) == stamp);
        Ok(Some((data, remember.then_some(stamp))))
    }
}

fn open_dir(path: &Path) -> Option<File> {
    let flags = OFlags::RDONLY | OFlags::DIRECTORY | OFlags::CLOEXEC;
    Some(File::from(open(path, flags, Mode::empty()).ok()?))
}

/// Open the task once for all five documents. Relative opens keep each
/// lookup in the checked folder, even if a task moves during a search.
fn task_folder(root: &File, relative: &Path) -> Option<File> {
    let mut dir = root.try_clone().ok()?;
    for part in relative.components() {
        let std::path::Component::Normal(name) = part else { return None };
        let flags = OFlags::RDONLY | OFlags::DIRECTORY | OFlags::CLOEXEC | OFlags::NOFOLLOW;
        dir = File::from(openat(&dir, name, flags, Mode::empty()).ok()?);
    }
    Some(dir)
}

/// A name that should not be opened for a search: hidden, or a credential by its look.
pub fn private_name(path: &str) -> bool {
    let lower = path.to_lowercase();
    let name = lower.rsplit('/').next().unwrap_or(&lower);
    let words = [
        "secret", "credential", "password", "passwd", "token", "id_rsa", "id_ed25519", "id_ecdsa", "id_dsa", "private_key", "privatekey", "apikey",
        "api_key", "service-account", "service_account", "kubeconfig", "secring", "wallet.dat", "tfstate",
    ];
    let ends = [
        ".pem", ".key", ".p12", ".pfx", ".p8", ".pkcs8", ".der", ".keystore", ".jks", ".asc", ".gpg", ".age", ".kdbx", ".ovpn", ".tfvars", ".env",
        ".sql", ".sqlite", ".sqlite3", ".db",
    ];
    lower.split('/').any(|part| part.starts_with('.'))
        || name == "auth.json"
        || name.starts_with("env.")
        || words.iter().any(|w| name.contains(w))
        || ends.iter().any(|ext| name.ends_with(ext))
}

/// Keeps at most `PER_SOURCE` hits of a source and counts the rest.
struct Take<'a> {
    found: &'a mut Found,
    source: Source,
    kept: usize,
    more: usize,
}

impl<'a> Take<'a> {
    fn new(found: &'a mut Found, source: Source) -> Self {
        Take { found, source, kept: 0, more: 0 }
    }

    fn push(&mut self, text: &str, terms: &[String], hit: impl FnOnce(String, Range<usize>) -> Hit) {
        if self.kept < PER_SOURCE {
            self.kept += 1;
            let (snippet, mark) = snippet(text, terms);
            self.found.hits.push(hit(snippet, mark));
        } else {
            self.more += 1;
        }
    }
}

impl Drop for Take<'_> {
    fn drop(&mut self) {
        if self.more > 0 {
            self.found.more.push((self.source, self.more));
        }
    }
}

const TASK_FILES: [&str; 5] = ["task.md", "spec.md", "decision.md", "state.md", "log.md"];

fn search_tasks(index: &mut Index, query: &Query, places: &[&Where], stop: &AtomicBool, found: &mut Found) {
    let mut take = Take::new(found, Source::Tasks);
    for place in places {
        let Some(root) = open_dir(Path::new(&place.dir)) else { continue };
        for task in &place.tasks {
            if stop.load(Ordering::Relaxed) {
                return;
            }
            let path = Path::new(&task.path);
            let folder = if path.file_name().is_some_and(|n| n == "task.md") { path.parent().unwrap_or(path) } else { path };
            let Ok(relative) = folder.strip_prefix(&place.dir) else { continue };
            let Some(dir) = task_folder(&root, relative) else { continue };
            for name in TASK_FILES {
                let Ok(Some((data, stamp))) = index.read(&dir, name, Source::Tasks, &query.terms) else { continue };
                let Ok(text) = std::str::from_utf8(&data) else { continue };
                if let Some(stamp) = stamp {
                    let mut filter = Box::new(Filter([0; 64]));
                    filter.add(text);
                    index.files.insert(stamp, filter);
                }
                if !has_all(text, &query.terms) {
                    continue;
                }
                take.push(text, &query.terms, |snippet, mark| Hit {
                    source: Source::Tasks,
                    project: place.name.clone(),
                    title: task.title.clone(),
                    part: format!("{} · {name}", task.state),
                    snippet,
                    mark,
                    place: Place::Task { project: place.name.clone(), id: task.id.clone() },
                });
                // One row per task: its first file that holds every term.
                break;
            }
        }
    }
}

/// The start of the name of every conversation saved for the checkout in `dir`.
pub fn thread_prefix(dir: &str) -> String {
    let hash = dir.bytes().fold(0xcbf29ce484222325u64, |h, b| (h ^ b as u64).wrapping_mul(0x100000001b3));
    format!("{hash:016x}-")
}

// Borrow ordinary text from the saved chat. Flattening the unused fields
// requires objects, so positional arrays cannot turn into chat messages.
#[derive(serde::Deserialize)]
struct Message<'a> {
    #[serde(borrow, default)]
    kind: Cow<'a, str>,
    #[serde(borrow, default)]
    text: Cow<'a, str>,
    #[serde(borrow, default)]
    detail: Cow<'a, str>,
    #[serde(flatten)]
    _other: serde::de::IgnoredAny,
}

fn messages(data: &[u8]) -> Option<Vec<Message<'_>>> {
    #[derive(serde::Deserialize)]
    struct Chat<'a> {
        #[serde(borrow)]
        items: Vec<Message<'a>>,
        #[serde(flatten)]
        _other: serde::de::IgnoredAny,
    }
    if let Ok(chat) = serde_json::from_slice::<Chat>(data) {
        return Some(chat.items);
    }
    // Keep readable neighbors and original indices even when an older
    // record has non-string fields.
    let saved: serde_json::Value = serde_json::from_slice(data).ok()?;
    let field = |v: &serde_json::Value| Cow::Owned(v.as_str().unwrap_or_default().to_string());
    Some(
        saved["items"]
            .as_array()?
            .iter()
            .map(|v| Message {
                kind: field(&v["kind"]),
                text: field(&v["text"]),
                detail: field(&v["detail"]),
                _other: serde::de::IgnoredAny,
            })
            .collect(),
    )
}

fn search_chats(index: &mut Index, query: &Query, places: &[&Where], threads: &Path, stop: &AtomicBool, found: &mut Found) {
    if stop.load(Ordering::Relaxed) {
        return;
    }
    let Some(dir) = open_dir(threads) else { return };
    let Ok(listed) = std::fs::read_dir(threads) else { return };
    let names: Vec<String> = listed
        .take_while(|_| !stop.load(Ordering::Relaxed))
        .filter_map(|e| e.ok()?.file_name().into_string().ok())
        .filter(|n| n.ends_with(".json"))
        .collect();
    let mut skipped = 0;
    let mut take = Take::new(found, Source::Chats);
    for place in places {
        let prefix = thread_prefix(&place.dir);
        for name in names.iter().filter(|n| n.starts_with(&prefix)) {
            if stop.load(Ordering::Relaxed) {
                return;
            }
            let of = &name[prefix.len()..name.len() - ".json".len()];
            // Only a conversation the app would still open: this project's agent, a fork it
            // lists, a task it lists.
            let (title, open) = if of == "project" {
                ("Super Agent".to_string(), Place::ProjectChat { project: place.name.clone(), at: None })
            } else if let Some(fork) = of.strip_prefix("fork-").filter(|f| place.forks.iter().any(|have| have == f)) {
                (format!("Fork {fork}"), Place::ForkChat { project: place.name.clone(), fork: fork.to_string(), at: None })
            } else if let Some(task) = place.tasks.iter().find(|t| t.id == of) {
                (task.title.clone(), Place::TaskChat { project: place.name.clone(), id: task.id.clone(), at: None })
            } else {
                continue;
            };
            let (data, stamp) = match index.read(&dir, name, Source::Chats, &query.terms) {
                Ok(Some(read)) => read,
                Ok(None) => continue,
                Err(error) => {
                    if error.kind() == std::io::ErrorKind::FileTooLarge {
                        skipped += 1;
                    }
                    continue;
                }
            };
            let Some(items) = messages(&data) else { continue };
            let mut filter = stamp.map(|key| (key, Box::new(Filter([0; 64]))));
            for (position, item) in items.iter().enumerate() {
                if stop.load(Ordering::Relaxed) {
                    return;
                }
                let said = item.text.as_ref();
                let (who, text) = match item.kind.as_ref() {
                    "you" => ("You", Cow::Borrowed(said)),
                    "agent" => ("Agent", Cow::Borrowed(said)),
                    "tool" => ("Step", Cow::Owned(format!("{said}\n{}", item.detail))),
                    // A notice from co:op is not something anyone said.
                    _ => continue,
                };
                if let Some((_, filter)) = &mut filter {
                    filter.add(&text);
                }
                if !has_all(&text, &query.terms) {
                    continue;
                }
                take.push(&text, &query.terms, |snippet, mark| Hit {
                    source: Source::Chats,
                    project: place.name.clone(),
                    title: title.clone(),
                    part: who.to_string(),
                    snippet,
                    mark,
                    place: open.clone().at((position, text_mark(said))),
                });
            }
            if let Some((stamp, filter)) = filter {
                index.files.insert(stamp, filter);
            }
        }
    }
    drop(take);
    if skipped > 0 {
        found.notes.push(format!("{skipped} very long {} not searched.", if skipped == 1 { "conversation was" } else { "conversations were" }));
    }
}

fn search_notes(query: &Query, places: &[&Where], notes: &[Note], stop: &AtomicBool, found: &mut Found) {
    let mut take = Take::new(found, Source::Notes);
    for note in notes.iter().filter(|n| places.iter().any(|p| p.name == n.project && p.forks.iter().any(|f| *f == n.fork))) {
        if stop.load(Ordering::Relaxed) {
            return;
        }
        if !has_all(&note.text, &query.terms) {
            continue;
        }
        take.push(&note.text, &query.terms, |snippet, mark| Hit {
            source: Source::Notes,
            project: note.project.clone(),
            title: format!("Fork {}", note.fork),
            part: note.at.clone(),
            snippet,
            mark,
            place: Place::Fork { project: note.project.clone(), fork: note.fork.clone() },
        });
    }
}

/// The most a Git search may print before it counts as failed.
const MOST_GIT_OUTPUT: u64 = 8 << 20;

/// What a reading Git command printed, or `None` when it failed, took too long, printed more
/// than `MOST_GIT_OUTPUT` or was stopped. The command is ended as soon as `stop` is set, so
/// typing on does not leave earlier searches running.
fn git(dir: &str, args: &[&str], stop: &AtomicBool) -> Option<Vec<u8>> {
    use std::io::Read as _;
    use std::process::Stdio;
    use std::sync::mpsc::RecvTimeoutError;
    let mut cmd = crate::git::reader(dir, args).ok()?;
    let mut child = cmd.stdin(Stdio::null()).stdout(Stdio::piped()).stderr(Stdio::null()).spawn().ok()?;
    let pipe = child.stdout.take()?;
    let (send, recv) = std::sync::mpsc::sync_channel(1);
    std::thread::spawn(move || {
        let mut data = Vec::new();
        let read = pipe.take(MOST_GIT_OUTPUT + 1).read_to_end(&mut data);
        let _ = send.send(read.map(|_| data));
    });
    let began = std::time::Instant::now();
    let over = |began: std::time::Instant| stop.load(Ordering::Relaxed) || began.elapsed() >= GIT_WAIT;
    let out = loop {
        match recv.recv_timeout(std::time::Duration::from_millis(20)) {
            Ok(out) => break out.ok().filter(|data| data.len() as u64 <= MOST_GIT_OUTPUT),
            Err(RecvTimeoutError::Timeout) if !over(began) => {}
            Err(_) => break None,
        }
    };
    let status = loop {
        if out.is_none() || over(began) {
            let _ = child.kill();
            let _ = child.wait();
            return None;
        }
        match child.try_wait() {
            Ok(Some(status)) => break status,
            Ok(None) => std::thread::sleep(std::time::Duration::from_millis(5)),
            Err(_) => return None,
        }
    };
    // `git grep` ends with 1 when nothing matched.
    (status.success() || status.code() == Some(1)).then_some(out?)
}

fn search_commits(query: &Query, places: &[&Where], stop: &AtomicBool, found: &mut Found) {
    let mut failed = Vec::new();
    let mut take = Take::new(found, Source::Commits);
    for place in places {
        if stop.load(Ordering::Relaxed) {
            return;
        }
        let greps: Vec<String> = query.terms.iter().map(|t| format!("--grep={t}")).collect();
        let mut args = vec!["log", "-n", "200", "-i", "-F", "--all-match", "--no-color", "--format=%H%x1f%cs%x1f%s%x1f%b%x1e"];
        args.extend(greps.iter().map(String::as_str));
        let Some(out) = git(&place.dir, &args, stop) else {
            failed.push(place.name.clone());
            continue;
        };
        let text = String::from_utf8_lossy(&out);
        for commit in text.split('\x1e').map(str::trim).filter(|c| !c.is_empty()) {
            let mut fields = commit.splitn(4, '\x1f');
            let (Some(sha), Some(day), Some(subject)) = (fields.next(), fields.next(), fields.next()) else { continue };
            // A commit message may hold the separators, so a record is a commit only when it
            // starts with a whole commit id. Anything else is text someone wrote.
            if !matches!(sha.len(), 40 | 64) || !sha.bytes().all(|b| b.is_ascii_hexdigit()) {
                continue;
            }
            let message = format!("{subject}\n{}", fields.next().unwrap_or_default());
            // Git matched each term somewhere in the message; a term split over two lines by
            // Git's own matching would have no place to mark.
            if !has_all(&message, &query.terms) {
                continue;
            }
            take.push(&message, &query.terms, |snippet, mark| Hit {
                source: Source::Commits,
                project: place.name.clone(),
                title: subject.to_string(),
                part: format!("{} · {day}", &sha[..sha.len().min(9)]),
                snippet,
                mark,
                place: Place::Commit { project: place.name.clone(), sha: sha.to_string() },
            });
        }
    }
    drop(take);
    if !failed.is_empty() {
        found.notes.push(format!("Commits of {} could not be searched.", failed.join(", ")));
    }
}

fn search_code(query: &Query, places: &[&Where], stop: &AtomicBool, found: &mut Found) {
    let mut failed = Vec::new();
    let mut take = Take::new(found, Source::Code);
    for place in places {
        if stop.load(Ordering::Relaxed) {
            return;
        }
        // Each file must hold every term; the lines shown hold any of them. Text files only,
        // tracked or new, never one the project ignores.
        let mut args = vec!["grep", "-n", "-I", "-i", "-F", "-z", "--untracked", "--no-color", "--no-column", "--no-full-name", "--no-textconv", "--all-match", "--max-count=1"];
        for term in &query.terms {
            args.extend(["-e", term.as_str()]);
        }
        // Do not walk the hidden archive a second time as source code.
        args.extend(["--", ".", ":(exclude,glob)**/.*", ":(exclude,glob)**/.*/**"]);
        let Some(out) = git(&place.dir, &args, stop) else {
            failed.push(place.name.clone());
            continue;
        };
        // With -z: path NUL line NUL text newline. A path may hold a newline, so the fields
        // are read in order and never by splitting at newlines.
        let mut rest = &out[..];
        while !rest.is_empty() {
            let Some(end) = rest.iter().position(|b| *b == 0) else { break };
            let (path, after) = (&rest[..end], &rest[end + 1..]);
            let Some(end) = after.iter().position(|b| *b == 0) else { break };
            let (line, after) = (&after[..end], &after[end + 1..]);
            let end = after.iter().position(|b| *b == b'\n').unwrap_or(after.len());
            let text = &after[..end];
            rest = &after[(end + 1).min(after.len())..];
            let (Ok(path), Ok(line)) = (std::str::from_utf8(path), std::str::from_utf8(line).unwrap_or("").parse::<u32>()) else { continue };
            if private_name(path) || path.split('/').any(|p| p == "..") || path.starts_with('/') || path.chars().any(|c| c.is_control() || reorders(c)) {
                continue;
            }
            let text = String::from_utf8_lossy(text);
            take.push(&text, &query.terms, |snippet, mark| Hit {
                source: Source::Code,
                project: place.name.clone(),
                title: path.to_string(),
                part: format!("line {line}"),
                snippet,
                mark,
                place: Place::File { dir: place.dir.clone(), path: path.to_string(), line },
            });
        }
    }
    drop(take);
    if !failed.is_empty() {
        found.notes.push(format!("Files of {} could not be searched.", failed.join(", ")));
    }
}

/// Everything that holds every term of `query`, in the projects of `places` that it names.
/// `threads` is the folder of saved conversations. `stop` ends the work early: what was found
/// until then is returned and should be dropped by the caller.
pub fn run(index: &mut Index, query: &Query, places: &[Where], notes: &[Note], threads: &Path, stop: &AtomicBool) -> Found {
    let mut found = Found::default();
    if query.terms.is_empty() || stop.load(Ordering::Relaxed) {
        return found;
    }
    index.begin();
    let selected: Vec<_> = places.iter().filter(|p| query.matches_project(&p.name)).collect();
    if selected.is_empty() {
        return found;
    }
    let places = selected.as_slice();
    // Git and the archive each account for much of a large search. Overlap
    // them on one extra worker, then append in the usual source order.
    let mut git = Found::default();
    std::thread::scope(|scope| {
        if query.wants(Source::Commits) || query.wants(Source::Code) {
            scope.spawn(|| {
                if query.wants(Source::Commits) {
                    search_commits(query, places, stop, &mut git);
                }
                if query.wants(Source::Code) {
                    search_code(query, places, stop, &mut git);
                }
            });
        }
        if query.wants(Source::Tasks) {
            search_tasks(index, query, places, stop, &mut found);
        }
        if query.wants(Source::Chats) {
            search_chats(index, query, places, threads, stop, &mut found);
        }
        if query.wants(Source::Notes) {
            search_notes(query, places, notes, stop, &mut found);
        }
    });
    found.hits.extend(git.hits);
    found.more.extend(git.more);
    found.notes.extend(git.notes);
    found
}

/// What a search finds in the simulated projects: one row per source, made from the words asked
/// for, so a picture shows the list without anyone's files.
pub fn simulated(query: &Query, places: &[Where]) -> Found {
    let mut found = Found::default();
    let (Some(term), Some(place)) = (query.terms.first(), places.iter().find(|p| query.project.as_ref().is_none_or(|w| p.name.contains(w.as_str())))) else {
        return found;
    };
    let task = place.tasks.first();
    let rows: [(Source, String, &str, String, Place); 5] = [
        (
            Source::Tasks,
            task.map_or("A task".to_string(), |t| t.title.clone()),
            "In progress · decision.md",
            format!("Should the handler reject a request when the {term} is missing?"),
            Place::Task { project: place.name.clone(), id: task.map_or(String::new(), |t| t.id.clone()) },
        ),
        (
            Source::Chats,
            "Super Agent".to_string(),
            "Agent",
            format!("The {term} is checked before the body is parsed, in internal/api/handler.go."),
            Place::ProjectChat { project: place.name.clone(), at: None },
        ),
        (
            Source::Notes,
            format!("Fork {}", place.forks.first().map_or("quota", String::as_str)),
            "internal/api/handler.go:42",
            format!("Compare the {term} in constant time."),
            Place::Fork { project: place.name.clone(), fork: place.forks.first().cloned().unwrap_or_default() },
        ),
        (
            Source::Commits,
            format!("Verify the {term} before parsing"),
            "3f2a91c0d · 2026-12-18",
            format!("Verify the {term} before parsing"),
            Place::Commit { project: place.name.clone(), sha: "3f2a91c0d".into() },
        ),
        (
            Source::Code,
            "internal/api/handler.go".to_string(),
            "line 42",
            format!("// verify the {term} against the shared key"),
            Place::File { dir: place.dir.clone(), path: "internal/api/handler.go".into(), line: 42 },
        ),
    ];
    for (source, title, part, text, place_at) in rows {
        if !query.wants(source) {
            continue;
        }
        let (snippet, mark) = snippet(&text, &query.terms);
        found.hits.push(Hit { source, project: place.name.clone(), title, part: part.to_string(), snippet, mark, place: place_at });
    }
    found.more.push((Source::Code, 7));
    found
}

/// Where saved conversations are kept.
pub fn threads_dir() -> PathBuf {
    PathBuf::from(format!("{}/.local/state/coop-gui/threads", std::env::var("HOME").unwrap_or_default()))
}

#[cfg(test)]
mod tests {
    use super::*;

    fn terms(words: &[&str]) -> Vec<String> {
        words.iter().map(|w| w.to_string()).collect()
    }

    #[test]
    fn words_phrases_and_filters_are_read() {
        let q = parse(r#"Webhook "retry After" in:tasks in:chats project:Atlas x"#);
        assert_eq!(q.terms, ["webhook", "retry after"]);
        assert_eq!(q.sources, [Source::Tasks, Source::Chats]);
        assert_eq!(q.project.as_deref(), Some("atlas"));
        // An unknown filter is a word to look for; a quoted filter is text.
        assert_eq!(parse(r#"in:nowhere "in:tasks""#).terms, ["in:nowhere", "in:tasks"]);
        assert!(parse("a  ").terms.is_empty());
        // A phrase left open still counts.
        assert_eq!(parse(r#""signature check"#).terms, ["signature check"]);
    }

    #[test]
    fn a_snippet_is_one_line_around_the_first_term_with_its_place() {
        let text = "first line\nThe Webhook SIGNATURE is checked before the body is read.\nlast";
        let (s, mark) = snippet(text, &terms(&["signature", "body"]));
        assert_eq!(s, "The Webhook SIGNATURE is checked before the body is read.");
        assert_eq!(&s[mark], "SIGNATURE");
        // A long line is cut on both sides, on whole characters.
        let long = format!("{} é needle {}", "a".repeat(300), "b".repeat(300));
        let (s, mark) = snippet(&long, &terms(&["needle"]));
        assert!(s.starts_with('…') && s.ends_with('…') && s.chars().count() < SNIPPET + 4);
        assert_eq!(&s[mark], "needle");
        // Case that changes a character's length does not break the place.
        let (s, mark) = snippet("İstanbul straße", &terms(&["straße"]));
        assert_eq!(&s[mark], "straße");
    }

    #[test]
    fn private_names_are_left_out() {
        for name in [
            ".env", "a/.git/config", "config/credentials.json", "deploy/server.pem", "API_TOKEN.txt", "keys/id_rsa.pub", "prod.env", "env.production",
            "keys/id_ecdsa", "infra/terraform.tfstate", "infra/prod.tfvars", "gcp/service-account-ci.json", "dump/users.sql",
        ] {
            assert!(private_name(name), "{name}");
        }
        for name in ["src/main.rs", "docs/webhooks.md", "README.md"] {
            assert!(!private_name(name), "{name}");
        }
    }

    /// How long one search takes over an archive the size of a long-lived project: 3,000 tasks,
    /// 300 conversations of 200 KB and 2,000 source files. Run by hand with `--ignored --nocapture`.
    #[test]
    #[ignore]
    fn timing_on_a_large_archive() {
        let root = std::env::temp_dir().join(format!("coop-gui-search-large-{}", std::process::id()));
        let _ = std::fs::remove_dir_all(&root);
        let dir = root.join("big");
        let filler = "The queue drains one job at a time and records each attempt.\n".repeat(60);
        let mut tasks = Vec::new();
        for n in 0..3000 {
            let folder = dir.join(".agent/tasks/99_done").join(format!("task-{n}"));
            std::fs::create_dir_all(&folder).unwrap();
            for file in ["task.md", "state.md", "log.md"] {
                std::fs::write(folder.join(file), format!("{filler}{}", if n % 500 == 0 { "webhook signature\n" } else { "" })).unwrap();
            }
            tasks.push(TaskAt { id: format!("task-{n}"), title: format!("Task {n}"), state: "Done".into(), path: folder.to_str().unwrap().into() });
        }
        std::fs::create_dir_all(dir.join("src")).unwrap();
        for n in 0..2000 {
            std::fs::write(dir.join(format!("src/f{n}.rs")), format!("{filler}{}", if n % 400 == 0 { "// webhook signature\n" } else { "" })).unwrap();
        }
        let git = |args: &[&str]| {
            let out = std::process::Command::new("git")
                .args(["-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false"])
                .args(args)
                .current_dir(&dir)
                .output()
                .unwrap();
            assert!(out.status.success());
        };
        git(&["init", "-q"]);
        git(&["add", "src"]);
        git(&["commit", "-qm", "Verify the webhook signature"]);
        let threads = root.join("threads");
        std::fs::create_dir_all(&threads).unwrap();
        let said: Vec<_> = (0..3200).map(|_| serde_json::json!({"kind": "agent", "text": "The queue drains one job at a time and records it."})).collect();
        for n in 0..300 {
            let mut items = said.clone();
            if n % 50 == 0 {
                items.push(serde_json::json!({"kind": "you", "text": "webhook signature"}));
            }
            std::fs::write(threads.join(format!("{}task-{n}.json", thread_prefix(dir.to_str().unwrap()))), serde_json::json!({"items": items}).to_string()).unwrap();
        }
        let places = vec![Where { name: "big".into(), dir: dir.to_str().unwrap().into(), tasks, forks: Vec::new() }];
        // Time the queries on settled files, as in an existing archive.
        std::thread::sleep(Duration::from_secs(3));
        let mut index = Index::default();
        for typed in ["webhook signature", "\"webhook signature\"", "nothing-like-this"] {
            let began = std::time::Instant::now();
            let found = run(&mut index, &parse(typed), &places, &[], &threads, &AtomicBool::new(false));
            println!("{typed:?}: {} rows in {:?}", found.hits.len(), began.elapsed());
        }
        let _ = std::fs::remove_dir_all(&root);
    }

    struct Fixture {
        root: PathBuf,
        places: Vec<Where>,
    }

    impl Fixture {
        /// Two checkouts with one folder name, each with one open and one done task, a
        /// conversation per task and per project, and a commit.
        fn new(name: &str) -> Fixture {
            let root = std::env::temp_dir().join(format!("coop-gui-search-{name}-{}", std::process::id()));
            let _ = std::fs::remove_dir_all(&root);
            let mut places = Vec::new();
            for (parent, word) in [("one", "alpha"), ("two", "beta")] {
                let dir = root.join(parent).join("api");
                let mut tasks = Vec::new();
                for (state, id) in [("00_todo", "open-task"), ("99_done", "old-task")] {
                    let folder = dir.join(".agent/tasks").join(state).join(id);
                    std::fs::create_dir_all(&folder).unwrap();
                    std::fs::write(folder.join("task.md"), format!("# {id}\n\nCheck the webhook signature for {word}.\n")).unwrap();
                    std::fs::write(folder.join("decision.md"), format!("Question: rotate the {word} key?\n")).unwrap();
                    tasks.push(TaskAt { id: id.into(), title: format!("{id} of {word}"), state: "Todo".into(), path: folder.to_str().unwrap().into() });
                }
                std::fs::create_dir_all(dir.join("src")).unwrap();
                std::fs::write(dir.join("src/hook.rs"), format!("// verify the webhook signature\nfn {word}() {{}}\n")).unwrap();
                std::fs::write(dir.join(".gitignore"), "ignored.txt\n").unwrap();
                std::fs::write(dir.join("ignored.txt"), "webhook signature in an ignored file\n").unwrap();
                std::fs::write(dir.join("credentials.txt"), "webhook signature beside a key\n").unwrap();
                let git = |args: &[&str]| {
                    let out = std::process::Command::new("git")
                        .args(["-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false"])
                        .args(args)
                        .current_dir(&dir)
                        .output()
                        .unwrap();
                    assert!(out.status.success(), "git {args:?}: {}", String::from_utf8_lossy(&out.stderr));
                };
                git(&["init", "-q"]);
                git(&["add", "src", ".gitignore"]);
                git(&["commit", "-qm", &format!("Verify the webhook signature\n\nFor {word}, before the body is parsed.")]);
                places.push(Where { name: format!("api-{parent}"), dir: dir.to_str().unwrap().into(), tasks, forks: vec!["quota".into()] });
            }
            let threads = root.join("threads");
            std::fs::create_dir_all(&threads).unwrap();
            for place in &places {
                let save = |of: &str, said: &str| {
                    let items = serde_json::json!({"items": [
                        {"kind": "you", "text": format!("Why does the webhook signature fail? {said}")},
                        {"kind": "agent", "text": "The clock was wrong."},
                        {"kind": "tool", "text": "Ran the tests", "detail": "ok webhook signature test"},
                        {"kind": "coop", "text": "webhook signature in a notice"},
                    ]});
                    std::fs::write(threads.join(format!("{}{of}.json", thread_prefix(&place.dir))), items.to_string()).unwrap();
                };
                save("project", &place.name);
                save("open-task", &place.name);
                save("fork-quota", &place.name);
                // A conversation of a task and of a fork the app no longer lists.
                save("gone-task", &place.name);
                save("fork-gone", &place.name);
            }
            Fixture { root, places }
        }

        fn run(&self, typed: &str, notes: &[Note]) -> Found {
            run(&mut Index::default(), &parse(typed), &self.places, notes, &self.root.join("threads"), &AtomicBool::new(false))
        }
    }

    impl Drop for Fixture {
        fn drop(&mut self) {
            let _ = std::fs::remove_dir_all(&self.root);
        }
    }

    fn count(found: &Found, source: Source) -> usize {
        found.hits.iter().filter(|h| h.source == source).count()
    }

    #[test]
    fn a_warm_search_only_skips_definite_misses() {
        let mut fx = Fixture::new("filters");
        fx.places.truncate(1);
        let place = &fx.places[0];
        let task = Path::new(&place.tasks[0].path).join("task.md");
        let threads = fx.root.join("threads");
        let chat = threads.join(format!("{}project.json", thread_prefix(&place.dir)));
        std::fs::write(&task, "café blue 12").unwrap();
        std::fs::write(&chat, r#"{"items":[{"kind":"tool","text":"doing","detail":"\u006dain\nline"}]}"#).unwrap();
        let mut index = Index::default();
        let search = |index: &mut Index, typed: &str| run(index, &parse(typed), &fx.places, &[], &threads, &AtomicBool::new(false));
        // Exercise the actual quiet interval, including its immediate reread path.
        let started = Instant::now();
        assert!(search(&mut index, "in:chats in:tasks absent").hits.is_empty());
        std::thread::sleep(Duration::from_secs(3).saturating_sub(started.elapsed()));
        assert!(search(&mut index, "in:chats in:tasks absent").hits.is_empty());
        let dir = open_dir(task.parent().unwrap()).unwrap();
        assert!(index.read(&dir, "task.md", Source::Tasks, &terms(&["unrelated"])).unwrap().is_none());
        for typed in
            ["in:tasks caFÉ", "in:tasks 12", "in:chats MAIN", "in:chats \"doing\nmain\"", "in:tasks blue", "in:chats project:ONE webhook"]
        {
            let result = search(&mut index, typed);
            assert!(!result.hits.is_empty(), "{typed}");
            assert_eq!(result, fx.run(typed, &[]), "{typed}");
        }
        // An exhausted index still reads the file and cannot grow.
        let mut full = Index::default();
        let metadata = task.metadata().unwrap();
        for i in 0..INDEX_FILES {
            let mut stamp = Stamp::of(Source::Chats, &metadata);
            stamp.file.1 = i as u64;
            full.files.insert(stamp, Box::new(Filter([0; 64])));
        }
        assert_eq!(search(&mut full, "in:tasks blue").hits.len(), 1);
        assert_eq!(full.files.len(), INDEX_FILES);
        // Even restoring mtime after a same-size edit cannot hide a new match.
        let mtime = task.metadata().unwrap().modified().unwrap();
        std::fs::write(&task, "café pink 12").unwrap();
        File::options().write(true).open(&task).unwrap().set_modified(mtime).unwrap();
        assert_eq!(search(&mut index, "in:tasks pink").hits.len(), 1);
        let other = chat.with_extension("new");
        std::fs::write(&other, r#"{"items":[{"kind":"agent","text":"replaced"}]}"#).unwrap();
        std::fs::rename(&other, &chat).unwrap();
        assert_eq!(search(&mut index, "in:chats replaced").hits.len(), 1);
        std::fs::remove_file(&chat).unwrap();
        std::fs::remove_file(&task).unwrap();
        std::os::unix::fs::symlink("decision.md", task).unwrap();
        assert!(search(&mut index, "in:chats replaced").hits.is_empty());
        assert!(search(&mut index, "in:tasks pink").hits.is_empty());
        index.started = Some(Instant::now() - Duration::from_secs(301));
        index.begin();
        assert!(index.files.is_empty());
    }

    #[test]
    fn source_search_keeps_visible_untracked_files_and_skips_hidden_subtrees() {
        let fx = Fixture::new("hidden");
        let dir = Path::new(&fx.places[0].dir);
        for name in ["src/sub/new.file.rs", "src/.quiet/hide.rs", "src/sub/.hide", ".hidden/inside.rs"] {
            let path = dir.join(name);
            std::fs::create_dir_all(path.parent().unwrap()).unwrap();
            std::fs::write(path, "boundaryneedle").unwrap();
        }
        let found = fx.run("in:files boundaryneedle", &[]);
        assert_eq!(found.hits.len(), 1);
        assert_eq!(found.hits[0].title, "src/sub/new.file.rs");
    }

    #[test]
    fn messages_keep_escapes_and_indices_in_older_chats() {
        let items = messages(br#"{"items":[{"kind":"you","text":"line\nnext"},{"kind":"tool","detail":"ok"}]}"#).unwrap();
        assert_eq!(items[0].text, "line\nnext");
        assert!(matches!(items[1].detail, Cow::Borrowed("ok")));
        let older = messages(br#"{"items":[null,{"kind":"agent","text":"found","detail":false}]}"#).unwrap();
        assert_eq!(older[1].text, "found");
        assert_eq!(older[1].detail, "");
        let arrays = messages(br#"{"items":[["agent","ignored"],{"kind":"agent","text":"ok"}]}"#).unwrap();
        assert_eq!(arrays[0].kind, "");
        assert_eq!(arrays[1].text, "ok");
        assert!(messages(br#"[[{"kind":"agent","text":"ignored"}]]"#).is_none());
        assert!(messages(b"{").is_none());
    }

    #[test]
    fn every_source_is_searched_and_two_checkouts_of_one_name_stay_apart() {
        let fx = Fixture::new("all");
        let notes = [
            Note { project: "api-one".into(), fork: "quota".into(), at: "src/hook.rs:1".into(), text: "The webhook signature needs a constant-time compare.".into() },
            Note { project: "api-one".into(), fork: "gone".into(), at: "a:1".into(), text: "webhook signature on a fork that is gone".into() },
        ];
        let all = fx.run(r#""webhook signature""#, &notes);
        let mut sources: Vec<_> = all.hits.iter().map(|h| h.source).collect();
        sources.dedup();
        assert_eq!(sources, Source::ALL);
        // Two tasks in each of two projects; one row per task.
        assert_eq!(count(&all, Source::Tasks), 4);
        // Per project: the Super Agent, one task and one fork, each with the person's message
        // and the step's output. The notice, the removed task and the removed fork are not found.
        assert_eq!(count(&all, Source::Chats), 12);
        assert!(all.hits.iter().filter(|h| h.source == Source::Chats).all(|h| h.part == "You" || h.part == "Step"));
        assert_eq!(count(&all, Source::Notes), 1);
        assert_eq!(count(&all, Source::Commits), 2);
        // The tracked file only: not the ignored one, and not the one named like a credential.
        let files: Vec<&str> = all.hits.iter().filter(|h| h.source == Source::Code).map(|h| h.title.as_str()).collect();
        assert_eq!(files, ["src/hook.rs", "src/hook.rs"]);
        assert!(all.notes.is_empty() && all.more.is_empty());

        // A word only one checkout has finds only that checkout, in every source.
        let one = fx.run("webhook alpha", &notes);
        assert!(!one.hits.is_empty() && one.hits.iter().all(|h| h.project == "api-one"), "{:?}", one.hits);
        let file = one.hits.iter().find(|h| h.source == Source::Code).unwrap();
        assert_eq!(file.place, Place::File { dir: fx.places[0].dir.clone(), path: "src/hook.rs".into(), line: 1 });
        // A term in decision.md opens the task.
        let rotate = fx.run("rotate beta in:tasks", &[]);
        assert_eq!(rotate.hits.len(), 2);
        assert!(rotate.hits.iter().all(|h| h.part.ends_with("decision.md") && h.project == "api-two"));
        // Filters.
        assert!(fx.run("webhook signature in:commits", &notes).hits.iter().all(|h| h.source == Source::Commits));
        assert!(fx.run("webhook signature project:two", &notes).hits.iter().all(|h| h.project == "api-two"));
        assert!(fx.run("no-such-phrase-anywhere", &notes).hits.is_empty());
    }

    #[test]
    fn what_is_gone_or_linked_is_not_found_and_many_hits_are_counted() {
        let mut fx = Fixture::new("gone");
        let dir = PathBuf::from(&fx.places[0].dir);
        // A removed task file, and a task file replaced by a link to a file outside the checkout.
        std::fs::remove_dir_all(dir.join(".agent/tasks/00_todo/open-task")).unwrap();
        let outside = fx.root.join("outside.md");
        std::fs::write(&outside, "webhook signature outside the checkout").unwrap();
        let old = dir.join(".agent/tasks/99_done/old-task");
        for name in TASK_FILES {
            let _ = std::fs::remove_file(old.join(name));
        }
        #[cfg(unix)]
        std::os::unix::fs::symlink(&outside, old.join("task.md")).unwrap();
        fx.places.truncate(1);
        assert_eq!(count(&fx.run("webhook signature in:tasks", &[]), Source::Tasks), 0);
        // Searching a task that moved away does not put its folder back.
        assert!(!dir.join(".agent/tasks/00_todo/open-task").exists());
        let archived = old.with_file_name("moved");
        std::fs::rename(&old, &archived).unwrap();
        std::fs::write(archived.join("log.md"), "webhook signature").unwrap();
        std::os::unix::fs::symlink(&archived, &old).unwrap();
        assert_eq!(count(&fx.run("webhook signature in:tasks", &[]), Source::Tasks), 0);
        let prefix = thread_prefix(&fx.places[0].dir);
        let thread = |of: &str| fx.root.join("threads").join(format!("{prefix}{of}.json"));
        File::create(thread("project")).unwrap().set_len(MOST_THREAD_FILE + 1).unwrap();
        std::os::unix::fs::symlink(thread("project"), thread("old-task")).unwrap();
        let chats = fx.run("webhook signature in:chats", &[]);
        assert_eq!(chats.notes, ["1 very long conversation was not searched."]);
        assert_eq!(count(&chats, Source::Chats), 4);
        // A removed project's conversations are not searched once it is not listed.
        let none: Vec<Where> = Vec::new();
        assert!(
            run(&mut Index::default(), &parse("webhook"), &none, &[], &fx.root.join("threads"), &AtomicBool::new(false)).hits.is_empty()
        );
        // More hits than a source shows are counted.
        for n in 0..PER_SOURCE + 3 {
            std::fs::write(dir.join(format!("src/f{n}.rs")), "// webhook signature again\n").unwrap();
        }
        let many = fx.run("webhook signature in:files", &[]);
        assert_eq!(count(&many, Source::Code), PER_SOURCE);
        assert_eq!(many.more, [(Source::Code, 4)]);
        // A commit message that holds the record separators cannot pass as a commit of its own:
        // a row is a commit only by a whole commit id, so no other text reaches `git show`.
        let git = |args: &[&str]| {
            let out = std::process::Command::new("git")
                .args(["-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false"])
                .args(args)
                .current_dir(&dir)
                .output()
                .unwrap();
            assert!(out.status.success());
        };
        git(&["commit", "-q", "--allow-empty", "-m", "Forged\n\n\u{1e}--output=/tmp/owned\u{1f}2026-01-01\u{1f}Fix zebra retry\u{1f}zebra retry body"]);
        let forged = fx.run("zebra in:commits", &[]);
        assert!(forged.hits.iter().all(|h| matches!(&h.place, Place::Commit { sha, .. } if sha.len() == 40 && sha.bytes().all(|b| b.is_ascii_hexdigit()))), "{:?}", forged.hits);
        assert!(forged.hits.iter().all(|h| h.title == "Forged"));
        // A file whose name holds a newline or a control character is not listed, and the row
        // after it is still read.
        std::fs::write(dir.join("src/odd\nreal.rs"), "zebra crossing\n").unwrap();
        std::fs::write(dir.join("src/zz.rs"), "zebra crossing\n").unwrap();
        let odd = fx.run("zebra crossing in:files", &[]);
        let names: Vec<&str> = odd.hits.iter().map(|h| h.title.as_str()).collect();
        assert_eq!(names, ["src/zz.rs"]);
        // A stopped search returns early.
        let stopped = run(&mut Index::default(), &parse("webhook"), &fx.places, &[], &fx.root.join("threads"), &AtomicBool::new(true));
        assert!(stopped.hits.is_empty());
    }
}
