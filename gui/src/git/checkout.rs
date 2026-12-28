//! Only literal, reviewed paths in the project's own checkout. Keep the person's
//! staging area separate from the tree that will become the commit.
use super::{OpView, locate, op_view, reader};
use anyhow::{Context, Result, bail, ensure};
use notify::{PathOp, RecommendedWatcher, Watcher};
use rustix::fs::{Mode, OFlags, openat, renameat};
use sha2::{Digest, Sha256};
use std::collections::{HashMap, HashSet};
use std::fs::{self, File};
use std::io::{Read, Write};
use std::os::unix::fs::{DirBuilderExt, MetadataExt, OpenOptionsExt};
use std::path::Path;
use std::process::{Command, Stdio};

pub mod hunks;
pub mod undo;
use hunks::{Pick, Selection};

const STALE: &str = "The checkout changed. Review your selection again.";
const LIMIT: u64 = 16 << 20;
const PREVIEW: usize = 512 << 10;

fn blob(dir: &str, spec: &str, limit: u64) -> Option<Vec<u8>> {
    let mut cmd = reader(dir, &["cat-file", "blob", spec]).ok()?;
    cmd.stdin(Stdio::null());
    let out = super::capped_output(cmd, std::time::Duration::from_secs(30), limit).ok()?;
    out.status.success().then_some(out.stdout)
}

/// The object named by this patch, even after the branch or working file changes.
pub fn review_bytes(dir: &str, fork: Option<&str>, id: &str, limit: u64) -> Option<Vec<u8>> {
    if !crate::model::full_object_name(id) || id.bytes().all(|b| b == b'0') {
        return None;
    }
    match fork {
        Some(name) => crate::live::fork_output(dir, &["fork", "review", name, "--blob", id], limit),
        None => blob(dir, id, limit),
    }
}

#[derive(Clone, Debug, PartialEq, serde::Serialize, serde::Deserialize)]
pub struct Change {
    pub path: String,
    pub status: String,
    // None for entries we cannot safely read or replace. Deleted files have
    // an explicit fingerprint so a recreated file invalidates the review.
    fingerprint: Option<[u8; 32]>,
    /// A name that fails `safe_path`, as Git gave it (a byte that is not UTF-8 reads as U+FFFD).
    /// Its `path` is then only the row's key, never a file name.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    unsafe_name: Option<String>,
    /// For a new folder listed as one row (`collapsed`): how many new files it holds. Its `path`
    /// ends with a slash and it is never selectable: its files are acted on after it is opened.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub folder: Option<usize>,
}

impl Change {
    pub fn selectable(&self) -> bool {
        self.fingerprint.is_some()
    }

    /// The working file as the review read it, named by its content and mode: what a picture
    /// made from it belongs to. None for a deleted file and one the app does not read.
    pub fn version(&self) -> Option<String> {
        self.fingerprint.filter(|sum| *sum != [0; 32]).map(|sum| sum.iter().map(|b| format!("{b:02x}")).collect())
    }

    /// Why the file is read only, in the words its diff area shows; None when it can be acted on.
    /// The live `preview` and the demo both take the sentence from here.
    pub fn read_only_why(&self) -> Option<&'static str> {
        match (self.selectable(), &self.unsafe_name) {
            (true, _) => None,
            _ if self.folder.is_some() => Some("A new folder with many files. List its files to review, stage or discard them,\nor add the folder to .gitignore."),
            // Two short lines: a diff area's note row does not wrap.
            (false, Some(_)) => Some("Read only: its name holds characters co:op cannot pass to Git safely.\nRename the file and try again."),
            (false, None) => Some("Read only. This file is large, conflicted, or not a regular file."),
        }
    }

    /// The name a row shows, to draw through `model::path_line`.
    pub fn shown(&self) -> &str {
        self.unsafe_name.as_deref().unwrap_or(&self.path)
    }

    pub fn is_new(&self) -> bool {
        matches!(self.status.as_str(), "??" | "A " | "AM")
    }

    pub fn set_demo_content(&mut self, text: &str) {
        self.fingerprint = Some(Sha256::digest(text.as_bytes()).into());
    }
}

#[derive(Default, PartialEq)]
pub struct Snapshot {
    pub branch: String,
    head: String,
    staged: Vec<u8>,
    pub files: Vec<Change>,
    pub stats: HashMap<String, (u32, u32)>,
}

impl Snapshot {
    pub fn listing(files: Vec<Change>) -> Self {
        Self { files, ..Self::default() }
    }

    /// The commit the changes are measured from, as Git names it: what an earlier version read
    /// with `old_bytes` belongs to.
    pub fn base(&self) -> &str {
        &self.head
    }

    /// A changed file's bytes as that commit has it, exactly as stored: no filter and no
    /// conversion runs. None when the commit has no such file, the file is over `limit` bytes,
    /// or the name is not one the app reads. Reads at most `limit` bytes and one more.
    pub fn old_bytes(&self, dir: &str, file: &Change, limit: u64) -> Option<Vec<u8>> {
        // A full object name only, so nothing in it is read as an option or another revision.
        let named = matches!(self.head.len(), 40 | 64) && self.head.bytes().all(|b| b.is_ascii_hexdigit());
        if !named || file.unsafe_name.is_some() || file.folder.is_some() || matches!(file.status.as_str(), "??" | "A " | "AM") {
            return None;
        }
        // From the folder the changes are listed in, as their paths are.
        let spec = format!("{}:./{}", self.head, file.path);
        blob(dir, &spec, limit)
    }

    pub fn same_base(&self, other: &Self) -> bool {
        self.branch == other.branch && self.head == other.head && self.staged == other.staged
    }

    /// Staged renames, for display only: each staged deletion whose content is staged again
    /// under exactly one new path, keyed by both paths. Read from the staged raw diff the
    /// snapshot already holds (`--no-renames`), so Stage, Discard and Commit still act on each
    /// path alone. A content deleted or added more than once, or an empty file, pairs nothing.
    pub fn staged_renames(&self) -> HashMap<String, Moved> {
        // An empty blob, for SHA-1 and SHA-256 repositories: any two empty files would pair.
        const EMPTY: [&str; 2] =
            ["e69de29bb2d1d6434b8b29ae775ad8c2e48c5391", "473a0f4c3be8a93681a267e3b1e9a7dcda1185436fe141f7749120a303721813"];
        let mut gone: HashMap<&str, Vec<&str>> = HashMap::new();
        let mut added: HashMap<&str, Vec<&str>> = HashMap::new();
        let mut fields = self.staged.split(|&b| b == 0);
        // With --no-renames the raw diff alternates ":<mode> <mode> <id> <id> <status>" and one path.
        while let (Some(header), Some(path)) = (fields.next(), fields.next()) {
            let (Ok(header), Ok(path)) = (std::str::from_utf8(header), std::str::from_utf8(path)) else { continue };
            if !safe_path(path) {
                continue;
            }
            match header.split(' ').collect::<Vec<_>>()[..] {
                [_, _, id, _, "D"] if !EMPTY.contains(&id) => gone.entry(id).or_default().push(path),
                [_, _, _, id, "A"] if !EMPTY.contains(&id) => added.entry(id).or_default().push(path),
                _ => {}
            }
        }
        let mut out = HashMap::new();
        for (id, from) in gone {
            if let ([from], Some([to])) = (&from[..], added.get(id).map(Vec::as_slice)) {
                out.insert(to.to_string(), Moved::From(from.to_string()));
                out.insert(from.to_string(), Moved::To(to.to_string()));
            }
        }
        out
    }

    /// Each staged rename as the place of its new path in `files`, with the place of the path it
    /// left. The list shows the pair as one row; Git still takes each path alone.
    pub fn rename_pairs(&self) -> HashMap<usize, usize> {
        let renames = self.staged_renames();
        if renames.is_empty() {
            return HashMap::new();
        }
        let at: HashMap<&str, usize> = self.files.iter().enumerate().map(|(i, f)| (f.path.as_str(), i)).collect();
        renames
            .iter()
            .filter_map(|(to, moved)| match moved {
                Moved::From(from) => Some((*at.get(to.as_str())?, *at.get(from.as_str())?)),
                Moved::To(_) => None,
            })
            .collect()
    }

    /// How many changed files a person counts: a staged rename is one, as `git status` lists it.
    pub fn changed(&self) -> usize {
        self.files.len() - self.rename_pairs().len()
    }

    /// For a picture: `from` deleted and staged again as `to`, as `git mv` leaves them.
    pub fn simulate_rename(&mut self, from: &str, to: &str) {
        let id = "8f3c0e6b2d1a4c5e9b7f0a1d2c3e4f5a6b7c8d9e";
        let zero = "0".repeat(40);
        for (path, status, record) in
            [(from, "D ", format!(":100644 000000 {id} {zero} D")), (to, "A ", format!(":000000 100644 {zero} {id} A"))]
        {
            self.files.push(Change { path: path.into(), status: status.into(), fingerprint: Some([0; 32]), unsafe_name: None, folder: None });
            self.staged.extend(record.bytes().chain([0]).chain(path.bytes()).chain([0]));
        }
    }
}

/// Where a staged rename's other half is: on the new path's row, the path it came from; on the
/// deleted path's row, the path it went to.
#[derive(Clone, Debug, PartialEq, Eq)]
pub enum Moved {
    From(String),
    To(String),
}

impl Snapshot {
    /// For a picture: untracked files whose names fail the check, read as Git lists them.
    pub fn simulate_unsafe(&mut self, names: &[&[u8]]) {
        let rows: Vec<u8> = names.iter().flat_map(|name| [b"?? ".as_slice(), name, b"\0"].concat()).collect();
        self.files.extend(paths(&rows, None, None).unwrap_or_default());
    }
}

pub fn simulated(paths: &[String]) -> Snapshot {
    Snapshot {
        branch: "refs/heads/main".into(),
        files: paths.iter().map(|path| Change { path: path.clone(), status: " M".into(), fingerprint: Some([0; 32]), unsafe_name: None, folder: None }).collect(),
        ..Snapshot::default()
    }
}

/// `simulated`, with each file read: it has content the review can name, as a live one has.
#[cfg(test)]
pub fn simulated_read(paths: &[String]) -> Snapshot {
    let mut snapshot = simulated(paths);
    for file in &mut snapshot.files {
        file.fingerprint = Some([1; 32]);
    }
    snapshot
}

fn output(mut cmd: Command) -> Result<Vec<u8>> {
    let out = cmd.stdin(Stdio::null()).output()?;
    ensure!(out.status.success(), "{}", String::from_utf8_lossy(&out.stderr).trim().chars().take(500).collect::<String>());
    Ok(out.stdout)
}

// Every parent component is opened relative to the previous directory handle.
// Neither a symlink nor a directory in place of a leaf is a selectable file.
fn parent<'a>(root: &File, path: &'a str) -> Result<(File, &'a str)> {
    let mut parts = path.split('/');
    let name = parts.next_back().unwrap_or("");
    let mut dir = root.try_clone()?;
    for part in parts {
        dir = openat(&dir, part, OFlags::RDONLY | OFlags::DIRECTORY | OFlags::NOFOLLOW | OFlags::CLOEXEC, Mode::empty())?.into();
    }
    Ok((dir, name))
}

fn contents(root: &File, path: &str) -> Result<(Vec<u8>, u32)> {
    let (dir, name) = parent(root, path)?;
    let file: File = openat(dir, name, OFlags::RDONLY | OFlags::NOFOLLOW | OFlags::NONBLOCK | OFlags::CLOEXEC, Mode::empty())?.into();
    let meta = file.metadata()?;
    ensure!(meta.is_file() && meta.len() <= LIMIT, "Only regular files up to 16 MiB can be changed here.");
    let mut data = Vec::new();
    file.take(LIMIT + 1).read_to_end(&mut data)?;
    ensure!(data.len() as u64 <= LIMIT, "{STALE}");
    Ok((data, meta.mode()))
}

fn fingerprint(root: &File, path: &str, status: &str) -> Result<[u8; 32]> {
    if matches!(status, " D" | "D " | "MD") {
        // A deleted tracked file can have a missing parent, too.
        match contents(root, path) {
            Err(e) if e.downcast_ref::<rustix::io::Errno>() == Some(&rustix::io::Errno::NOENT) => return Ok([0; 32]),
            _ => bail!("{STALE}"),
        }
    }
    ensure!(matches!(status, " M" | "M " | "MM" | "A " | "AM" | "??"), "Unsupported change");
    let (data, mode) = contents(root, path)?;
    Ok(file_digest(&data, mode))
}

fn file_digest(data: &[u8], mode: u32) -> [u8; 32] {
    Sha256::new().chain_update(mode.to_le_bytes()).chain_update(data).finalize().into()
}

fn safe_path(name: &str) -> bool {
    name.split('/').all(|p| !matches!(p, "" | "." | "..") && !p.eq_ignore_ascii_case(".git")) && !name.chars().any(char::is_control)
}

fn paths(raw: &[u8], root: Option<&File>, wanted: Option<&HashSet<&str>>) -> Result<Vec<Change>> {
    let mut files: Vec<Change> = Vec::new();
    let mut seen = HashMap::new();
    for raw in raw.split(|&b| b == 0).filter(|row| !row.is_empty()) {
        ensure!(raw.len() > 3 && raw[2] == b' ', "Invalid Git file list.");
        let status = std::str::from_utf8(&raw[..2])?;
        let name = String::from_utf8_lossy(&raw[3..]);
        let safe = matches!(name, std::borrow::Cow::Borrowed(_)) && safe_path(&name);
        // An unsafe name's key is its exact bytes, escaped after a NUL: two such names stay two
        // rows, and none equals a real path, which holds no control character.
        let (path, unsafe_name) =
            if safe { (name.into_owned(), None) } else { (format!("\0{}", raw[3..].escape_ascii()), Some(name.into_owned())) };
        if let Some(other) = seen.insert(path.clone(), files.len()) {
            // A staged deletion plus an untracked replacement must not become
            // two independently disposable versions of the same file.
            files[other].fingerprint = None;
            seen.insert(path, other);
            continue;
        }
        let fingerprint = root
            .filter(|_| safe && wanted.is_none_or(|set| set.contains(path.as_str())))
            .and_then(|root| fingerprint(root, &path, status).ok());
        files.push(Change { path, status: status.into(), fingerprint, unsafe_name, folder: None });
    }
    Ok(files)
}

fn checkout_root(dir: &str) -> Result<super::Repo> {
    let repo = locate(Path::new(dir), true)?;
    ensure!(repo.work == fs::canonicalize(dir)?, "Open the repository root to review its changes.");
    Ok(repo)
}

// Linked worktrees keep their index and refs outside the working directory.
// Ignore Git's object store and transient locks, including those from readers.
pub fn watch(dir: &str, changes: async_channel::Sender<std::time::Instant>) -> Result<RecommendedWatcher> {
    watch_changes(dir, changes, |_| std::time::Instant::now())
}

// The window coalesces changes by time. The integration test observes the
// path instead, so a delayed event cannot stand in for the edit under test.
pub(super) fn watch_changes<T: Send + 'static>(
    dir: &str,
    changes: async_channel::Sender<T>,
    notice: impl Fn(&Path) -> T + Send + 'static,
) -> Result<RecommendedWatcher> {
    let repo = checkout_root(dir)?;
    let work = repo.work.clone();
    let common = repo.common.clone();
    let relevant = move |path: &Path| {
        if let Ok(p) = path.strip_prefix(&repo.git_dir)
            && matches!(p.to_str(), Some("" | "HEAD" | "index" | "config.worktree"))
        {
            return true;
        }
        if let Ok(p) = path.strip_prefix(&repo.common) {
            return matches!(p.to_str(), Some("" | "config" | "packed-refs" | "info/exclude"))
                || (p.starts_with("refs") && p.extension().is_none_or(|ext| ext != "lock"));
        }
        true
    };
    let mut watcher = notify::recommended_watcher(move |event: notify::Result<notify::Event>| {
        match event {
            // Close even a full channel so the next pass reinstalls the stream.
            Ok(e) if e.kind.is_access() => {}
            Ok(e) if !e.need_rescan() && !e.paths.contains(&repo.work) => {
                if let Some(path) = e.paths.iter().find(|p| relevant(p)) {
                    let _ = changes.try_send(notice(path));
                }
            }
            _ => {
                changes.close();
            }
        }
    })?;
    // One batch, so the macOS stream is built once for both folders.
    let mut ops = vec![PathOp::watch_recursive(&work)];
    if !common.starts_with(&work) {
        ops.push(PathOp::watch_recursive(&common));
    }
    watcher.update_paths(ops).map_err(|e| e.source)?;
    Ok(watcher)
}

fn status(dir: &str) -> Result<Vec<u8>> {
    output(reader(dir, &["status", "--porcelain=v1", "-z", "--untracked-files=all", "--no-renames"])?)
}

/// How many files of the checkout have uncommitted changes: a file staged and edited again counts
/// once, and each new file counts, also inside a wholly new folder. No file is opened or hashed.
pub fn changed_count(dir: &str) -> Result<usize> {
    Ok(count_entries(&status(dir)?))
}

/// The entries of a `git status --porcelain=v1 -z --no-renames`: one per path.
fn count_entries(raw: &[u8]) -> usize {
    raw.split(|b| *b == 0).filter(|entry| entry.len() > 3).count()
}

/// A new folder with more files than this is one row until it is opened (`open_folder`).
pub const FOLDER_ROWS: usize = 200;

/// The new folders a person opened, as (checkout, folder path with its slash), for as long as the
/// app runs.
static OPENED: std::sync::Mutex<Option<HashSet<(String, String)>>> = std::sync::Mutex::new(None);

/// Lists the files of a folder row from the next read of `dir` on.
pub fn open_folder(dir: &str, folder: &str) {
    OPENED.lock().unwrap_or_else(|e| e.into_inner()).get_or_insert_default().insert((dir.into(), folder.into()));
}

fn opened(dir: &str, folder: &str) -> bool {
    OPENED.lock().unwrap_or_else(|e| e.into_inner()).as_ref().is_some_and(|set| set.contains(&(dir.to_owned(), folder.to_owned())))
}

/// The status list for showing, with each large new folder as one row: a checkout can hold tens
/// of thousands of new files under one folder, and listing and hashing each froze Review. Git
/// names a wholly new folder once (`--untracked-files=normal`); one more read counts the files
/// under those folders. A folder of up to `FOLDER_ROWS` files, or one a person opened, is listed
/// file by file as before. The second value holds the rows of the folders kept whole. A write
/// never reads this list: it reads every file (`status`).
fn collapsed(dir: &str) -> Result<(Vec<u8>, Vec<Change>)> {
    let normal = output(reader(dir, &["status", "--porcelain=v1", "-z", "--untracked-files=normal", "--no-renames"])?)?;
    let names =
        normal.split(|&b| b == 0).filter(|row| row.starts_with(b"?? ") && row.ends_with(b"/")).map(|row| std::str::from_utf8(&row[3..]));
    // Not UTF-8: Git takes a path as bytes, and `paths` marks the name unsafe afterwards.
    let Ok(mut names) = names.collect::<Result<Vec<_>, _>>() else { return Ok((status(dir)?, Vec::new())) };
    if names.is_empty() {
        return Ok((normal, Vec::new()));
    }
    names.sort_unstable();
    let mut args = vec!["ls-files", "-z", "--others", "--exclude-standard", "--"];
    args.extend(&names);
    let mut list = reader(dir, &args)?;
    list.env("GIT_LITERAL_PATHSPECS", "1");
    // Too many folders for one command line, or any other failure: the full list still works.
    let Ok(listed) = output(list) else { return Ok((status(dir)?, Vec::new())) };
    let mut inside: HashMap<&str, Vec<&[u8]>> = HashMap::new();
    for file in listed.split(|&b| b == 0).filter(|f| !f.is_empty()) {
        // Git names disjoint folders with trailing slashes. Only the predecessor can match.
        let end = names.partition_point(|name| name.as_bytes() <= file);
        if let Some(folder) = names[..end].last().filter(|name| file.starts_with(name.as_bytes())) {
            inside.entry(folder).or_default().push(file);
        }
    }
    let (mut raw, mut whole) = (Vec::new(), Vec::new());
    for row in normal.split(|&b| b == 0).filter(|row| !row.is_empty()) {
        let folder = row.strip_prefix(b"?? ").filter(|name| name.ends_with(b"/")).and_then(|name| std::str::from_utf8(name).ok());
        match folder.map(|name| (name, inside.get(name).map_or(&[][..], Vec::as_slice))) {
            Some((name, files)) if files.len() > FOLDER_ROWS && !opened(dir, name) && safe_path(name.trim_end_matches('/')) => {
                whole.push(Change { path: name.into(), status: "??".into(), fingerprint: None, unsafe_name: None, folder: Some(files.len()) });
            }
            // A folder Git lists no file under (a nested repository) keeps the row Git gave it.
            Some((_, files)) if !files.is_empty() => {
                for file in files {
                    raw.extend_from_slice(b"?? ");
                    raw.extend_from_slice(file);
                    raw.push(0);
                }
            }
            _ => {
                raw.extend_from_slice(row);
                raw.push(0);
            }
        }
    }
    Ok((raw, whole))
}

/// `paths` over the list for showing, with the folder rows put where Git's order has them.
fn shown_paths(dir: &str, root: Option<&File>) -> Result<Vec<Change>> {
    let (raw, whole) = collapsed(dir)?;
    let mut files = paths(&raw, root, None)?;
    if !whole.is_empty() {
        // Git lists untracked paths last, in byte order: only that tail is put in order again.
        let tail = files.iter().position(|f| f.status == "??").unwrap_or(files.len());
        files.extend(whole);
        files[tail..].sort_by(|a, b| a.path.as_bytes().cmp(b.path.as_bytes()));
    }
    Ok(files)
}

/// Why a checkout on no branch is not read.
/// A write into a fork was refused: the review on screen is older than the fork, or its agent holds it.
pub const FORK_MOVED: &str = "The fork is busy or has changed since this page loaded.";
pub const NO_BRANCH: &str = "Switch to a branch to review local changes.";

// Share the list's path handling, without opening and hashing each changed file for a badge.
pub fn list(dir: &str) -> Result<Vec<Change>> {
    checkout_root(dir)?;
    shown_paths(dir, None)
}

fn staged_args(head: &str) -> [&str; 8] {
    ["diff", "--cached", "--raw", "-z", "--no-abbrev", "--no-renames", head, "--"]
}

pub fn inspect(dir: &str) -> Result<Snapshot> {
    inspect_paths(dir, None)
}

// A write still checks the complete index and all path collisions. Only
// hash the paths it can touch, and skip the sidebar's two diffstat reads.
fn inspect_paths(dir: &str, wanted: Option<&HashSet<&str>>) -> Result<Snapshot> {
    let repo = checkout_root(dir)?;
    let read = |args: &[&str]| -> Result<_> { output(reader(dir, args)?) };
    let refs = String::from_utf8(read(&["rev-parse", "--revs-only", "HEAD", "--symbolic-full-name", "HEAD", "--"])?)?;
    let mut lines = refs.lines();
    let (Some(head), Some(branch), None) = (lines.next(), lines.next(), lines.next()) else {
        bail!(NO_BRANCH);
    };
    ensure!(matches!(head.len(), 40 | 64) && head.bytes().all(|b| b.is_ascii_hexdigit()), "Invalid HEAD.");
    ensure!(branch.starts_with("refs/heads/"), NO_BRANCH);
    let (head, branch) = (head.to_owned(), branch.to_owned());
    let staged = read(&staged_args(&head))?;
    let root = File::open(&repo.work)?;
    let mut files = if wanted.is_some() { paths(&status(dir)?, Some(&root), wanted)? } else { shown_paths(dir, Some(&root))? };
    // Even a literal Git pathspec includes a directory's descendants. A file
    // replaced by a staged subtree (or vice versa) cannot be acted on alone.
    // With --no-renames the raw diff alternates a header and one path.
    let staged_paths: HashSet<_> = staged.split(|&b| b == 0).skip(1).step_by(2).collect();
    let mut staged_dirs = HashSet::new();
    for path in &staged_paths {
        for (i, &b) in path.iter().enumerate() {
            if b == b'/' {
                staged_dirs.insert(&path[..i]);
            }
        }
    }
    for file in &mut files {
        if staged_dirs.contains(file.path.as_bytes())
            || file.path.match_indices('/').any(|(i, _)| staged_paths.contains(&file.path.as_bytes()[..i]))
        {
            file.fingerprint = None;
        }
    }
    if wanted.is_some() {
        return Ok(Snapshot { branch, head, staged, files, stats: HashMap::new() });
    }
    // One batched read per layer, so the counts match the two preview sections.
    let mut stats = HashMap::new();
    for staged_only in [false, true] {
        let changed = if staged_only { !staged.is_empty() } else { files.iter().any(|f| f.status != "??" && !f.status.ends_with(' ')) };
        if !changed {
            continue;
        }
        let mut args = vec!["diff", "--numstat", "-z", "--no-ext-diff", "--no-textconv", "--no-renames"];
        if staged_only {
            args.extend(["--cached", &head]);
        }
        args.push("--");
        for row in read(&args)?.split(|&b| b == 0) {
            let Ok(line) = std::str::from_utf8(row) else { continue };
            let mut parts = line.splitn(3, '\t');
            if let (Some(a), Some(d), Some(name)) = (parts.next(), parts.next(), parts.next())
                && let (Ok(a), Ok(d)) = (a.parse::<u32>(), d.parse::<u32>())
            {
                let counts = stats.entry(name.to_owned()).or_insert((0, 0));
                counts.0 += a;
                counts.1 += d;
            }
        }
    }
    Ok(Snapshot { branch, head, staged, files, stats })
}

const PATCH_ARGS: &[&str] = &["diff", "--no-color", "--no-ext-diff", "--no-textconv", "--no-renames"];

fn read_patch(mut cmd: Command, limit: usize) -> Result<Vec<u8>> {
    let no_index = cmd.get_args().take_while(|arg| *arg != "--").any(|arg| arg == "--no-index");
    let mut child = cmd.env("GIT_LITERAL_PATHSPECS", "1").stdin(Stdio::null()).stdout(Stdio::piped()).stderr(Stdio::null()).spawn()?;
    let mut bytes = Vec::new();
    let read = child.stdout.take().unwrap().take(limit as u64 + 1).read_to_end(&mut bytes);
    let status = child.wait()?;
    read?;
    ensure!(status.success() || (no_index && status.code() == Some(1)) || bytes.len() > limit, "Git could not read this diff.");
    Ok(bytes)
}

fn append_section(text: &mut String, title: &str, bytes: &[u8]) {
    text.push_str(title);
    text.push('\n');
    text.push_str(&String::from_utf8_lossy(&bytes[..bytes.len().min(PREVIEW)]));
    if bytes.len() > PREVIEW {
        text.push_str("\nPreview truncated\n");
    }
}

// Read the two layers in batches. --raw -z identifies each patch by its
// literal path, even for names that Git quotes in a diff header. If the
// checkout moves or a batch is too large, fall back to the per-file reader.
pub fn previews(dir: &str, files: &[&Change]) -> Result<HashMap<String, String>> {
    let root = File::open(dir)?;
    let mut patches = HashMap::new();
    for file in files {
        if file.selectable() && file.status != "??" && fingerprint(&root, &file.path, &file.status).ok() == file.fingerprint {
            patches.insert(file.path.clone(), String::new());
        }
    }
    for (index, title) in ["Staged", "Working tree"].iter().enumerate() {
        let mut args = PATCH_ARGS.to_vec();
        args.extend(["--raw", "-z", "--patch"]);
        if index == 0 {
            args.push("--cached");
        }
        args.push("--");
        let start = args.len();
        args.extend(files.iter().filter(|f| f.status.as_bytes()[index] != b' ' && patches.contains_key(&f.path)).map(|f| f.path.as_str()));
        if args.len() == start {
            continue;
        }
        const LIMIT: usize = 8 << 20;
        let bytes = read_patch(reader(dir, &args)?, LIMIT)?;
        ensure!(bytes.len() <= LIMIT, "Large batch");
        let (raw, patch) = bytes.split_at(bytes.windows(2).position(|pair| pair == b"\0\0").context(STALE)? + 2);
        let mut names = raw.split(|&b| b == 0).skip(1).step_by(2);
        let mut rest = patch;
        let mut expected: HashSet<_> = args[start..].iter().copied().collect();
        while !rest.is_empty() {
            let path = std::str::from_utf8(names.next().context(STALE)?)?;
            ensure!(expected.remove(path) && rest.starts_with(b"diff --git "), "{STALE}");
            let end = rest.windows(12).position(|w| w == b"\ndiff --git ").map_or(rest.len(), |n| n + 1);
            append_section(patches.get_mut(path).context(STALE)?, title, &rest[..end]);
            rest = &rest[end..];
        }
        ensure!(expected.is_empty() && names.next() == Some(&b""[..]), "{STALE}");
    }
    Ok(patches)
}

/// A changed file's bytes in the working tree, only while it is still the file the review read:
/// a regular file inside `dir`, opened without following a link, of at most `limit` bytes.
pub fn working_bytes(dir: &str, file: &Change, limit: u64) -> Option<Vec<u8>> {
    if file.unsafe_name.is_some() || file.folder.is_some() {
        return None;
    }
    let root = File::open(dir).ok()?;
    let (data, mode) = contents(&root, &file.path).ok()?;
    (data.len() as u64 <= limit && Some(file_digest(&data, mode)) == file.fingerprint).then_some(data)
}

pub fn preview(dir: &str, file: &Change) -> Result<String> {
    let root = File::open(dir)?;
    if let Some(why) = file.read_only_why() {
        bail!(why);
    }
    if file.status == "??" {
        let (data, mode) = contents(&root, &file.path).context(STALE)?;
        ensure!(Some(file_digest(&data, mode)) == file.fingerprint, "{STALE}");
        if data.contains(&0) {
            return Ok(format!("Binary file · {} bytes", data.len()));
        }
        let mut text = String::from("New file\n");
        for line in String::from_utf8_lossy(&data[..data.len().min(PREVIEW)]).lines() {
            text.push('+');
            text.push_str(line);
            text.push('\n');
        }
        if data.len() > PREVIEW {
            text.push_str("Preview truncated");
        }
        return Ok(text);
    }
    ensure!(fingerprint(&root, &file.path, &file.status).ok() == file.fingerprint, "{STALE}");
    tracked_preview(file, "HEAD", |args| Ok(reader(dir, args)?))
}

fn tracked_preview(file: &Change, head: &str, command: impl Fn(&[&str]) -> Result<Command>) -> Result<String> {
    let mut text = String::new();
    for (index, title) in ["Staged", "Working tree"].iter().enumerate() {
        if file.status.as_bytes()[index] == b' ' {
            continue;
        }
        let mut args = PATCH_ARGS.to_vec();
        if index == 0 {
            args.extend(["--cached", head]);
        }
        args.extend(["--", &file.path]);
        append_section(&mut text, title, &read_patch(command(&args)?, PREVIEW)?);
    }
    Ok(text)
}

fn local(view: &OpView, args: &[&str]) -> Command {
    let mut cmd = view.command(args);
    cmd.env("GIT_ALLOW_PROTOCOL", "none").env("GIT_TERMINAL_PROMPT", "0").env("GIT_LITERAL_PATHSPECS", "1");
    cmd
}

// The companion CLI owns the lifecycle lock. Keep its stdin open for the
// whole mutation so a loop cannot start between validation and the write.
pub struct ForkWrite(std::process::Child);

impl Drop for ForkWrite {
    fn drop(&mut self) {
        drop(self.0.stdin.take());
        let _ = self.0.wait();
    }
}

impl ForkWrite {
    pub fn lock(parent: &str, name: &str, dir: &str, isolated: bool, operation: &str) -> Result<Self> {
        use std::io::{BufRead, BufReader};

        ensure!(!name.is_empty() && !super::same_file(Path::new(parent), Path::new(dir)), "The fork changed.");
        let mut guard = Self(
            Command::new(crate::live::find("coop"))
                .current_dir(parent)
                .args(["__desktop-fork-write", name, dir, operation])
                .env("PATH", crate::live::child_path())
                .env("COOP_NO_UPDATE_CHECK", "1")
                .stdin(Stdio::piped())
                .stdout(Stdio::piped())
                .stderr(Stdio::null())
                .spawn()?,
        );
        let mut line = String::new();
        BufReader::new(guard.0.stdout.take().unwrap()).take(64).read_line(&mut line)?;
        ensure!(line == format!("ready {isolated}\n"), FORK_MOVED);
        Ok(guard)
    }
}

pub(super) fn ensure_idle(dir: &str) -> Result<()> {
    let result = crate::ui::run_coop(&["coop".into(), "__desktop-checkout-status".into()], dir)?;
    ensure!(result.status.success(), "Could not check for a running loop.");
    let v: serde_json::Value = serde_json::from_slice(&result.stdout)?;
    ensure!(
        v["project"].as_str().is_some_and(|path| super::same_file(Path::new(path), Path::new(dir)))
            && v["version"].is_number()
            && !v["problems"]
                .as_array()
                .into_iter()
                .flatten()
                .filter_map(|p| p.as_str())
                .any(|p| p.starts_with("execution registry:") || p.starts_with("loop:")),
        "Could not check for a running loop."
    );
    ensure!(
        v["loop"]["running"] != true && !v["runs"].as_array().into_iter().flatten().any(|r| r["kind"] == "local-loop"),
        "Wait for the loop to finish."
    );
    Ok(())
}

pub(super) fn ensure_no_operation(git: &Path) -> Result<()> {
    for name in ["MERGE_HEAD", "CHERRY_PICK_HEAD", "REVERT_HEAD", "rebase-merge", "rebase-apply", "sequencer", "BISECT_LOG"] {
        ensure!(!git.join(name).try_exists()?, "Finish the current Git operation first.");
    }
    Ok(())
}

pub fn uncommit(dir: &str, branch: &str, upstream: &str, tip: &str) -> Result<String> {
    ensure_idle(dir)?;
    uncommit_tip(dir, branch, upstream, tip)
}

// Like reset --soft HEAD^, but compare both refs in the transaction. A commit
// or push that finished after the row was drawn must never undo a different tip.
pub(super) fn uncommit_tip(dir: &str, branch: &str, upstream: &str, tip: &str) -> Result<String> {
    let view = op_view(dir)?;
    let git = &view.repo.git_dir;
    let lock = git.join("index.lock");
    let _locked = fs::OpenOptions::new().write(true).create_new(true).mode(0o600).open(&lock).context("The Git index is busy. Try again.")?;
    let result = (|| -> Result<String> {
        ensure_no_operation(git)?;
        let read = |args: &[&str]| -> Result<_> { Ok(String::from_utf8(output(local(&view, args))?)?) };
        let refs =
            read(&["rev-parse", "HEAD", "@{upstream}", "--symbolic-full-name", "HEAD", "@{upstream}", "--abbrev-ref", "@{upstream}"])
                .context("Check the current branch and its upstream.")?;
        let fields = refs.lines().collect::<Vec<_>>();
        let [head, base, name, tracking, short] = fields.as_slice() else { bail!("{STALE}") };
        ensure!(*head == tip && name.strip_prefix("refs/heads/") == Some(branch) && *short == upstream, "{STALE}");
        let parents = read(&["rev-list", "-1", "--parents", head, "--not", base])?;
        let mut ids = parents.split_whitespace();
        ensure!(ids.next() == Some(tip), "This commit is already on the upstream branch.");
        let parent = ids.next().context("This commit has no local parent.")?;
        ensure!(ids.next().is_none(), "Uncommit a merge in a terminal to choose which parent to keep.");
        ensure!(read(&["ls-files", "--unmerged", "-z"])?.is_empty(), "Resolve the Git conflicts first.");
        ensure!(fs::read(git.join("HEAD"))? == view.head && view.repo.work == fs::canonicalize(dir)?, "{STALE}");

        let update = format!("verify {tracking}\0{base}\0update {name}\0{parent}\0{head}\0");
        rewind(&view, tip, &update)?;
        Ok(parent.to_owned())
    })();
    let _ = fs::remove_file(lock);
    result
}

// Reserve recovery before moving the branch. OpView's best-effort copy on
// drop would silently skip ORIG_HEAD if another writer already held its lock.
fn rewind(view: &OpView, tip: &str, update: &str) -> Result<()> {
    let git = &view.repo.git_dir;
    let lock = git.join("ORIG_HEAD.lock");
    let mut backup = fs::OpenOptions::new().write(true).create_new(true).mode(0o600).open(&lock).context("Git is updating ORIG_HEAD. Try again.")?;
    let result = (|| -> Result<()> {
        writeln!(backup, "{tip}")?;
        drop(backup);
        let mut child = local(view, &["update-ref", "--no-deref", "--stdin", "-z"]).stdin(Stdio::piped()).stderr(Stdio::piped()).spawn()?;
        let sent = child.stdin.take().unwrap().write_all(update.as_bytes());
        let out = child.wait_with_output()?;
        ensure!(out.status.success(), "Could not uncommit. The branch or its upstream changed or is busy.");
        sent?;
        fs::rename(&lock, git.join("ORIG_HEAD"))
            .with_context(|| format!("Uncommitted, but Git could not save ORIG_HEAD. The previous tip was {tip}."))
    })();
    if result.is_err() {
        let _ = fs::remove_file(lock);
    }
    result
}

// Only carry a partial selection across our own write. Both the expected
// file content and index come from the private copies, before publication.
pub struct Discard {
    folder: std::path::PathBuf,
    staged: Option<Vec<u8>>,
    partial: Option<(String, [u8; 32])>,
}

impl Discard {
    pub fn matches(&self, before: &Snapshot, after: &Snapshot, undo: Option<&undo::Undo>) -> bool {
        undo.is_some_and(|u| u.folder == self.folder)
            && before.head == after.head
            && before.branch == after.branch
            && self.staged.as_ref().unwrap_or(&before.staged) == &after.staged
            && self.partial.as_ref().is_none_or(|(path, expected)| {
                after.files.iter().find(|f| f.path == *path).is_none_or(|f| f.fingerprint == Some(*expected))
            })
    }
}

pub fn apply(dir: &str, before: &Snapshot, selected: &Selection, message: Option<&str>) -> Result<Option<Discard>> {
    ensure!(!selected.is_empty() && message.is_none_or(|m| !m.trim().is_empty()), "Select files and enter a commit message.");
    ensure_idle(dir)?;
    write(dir, before, selected, message)
}

// Kept separate so a scratch repository can exercise the Git operation
// without starting co:op or relying on a running desktop.
#[cfg(test)]
pub(super) fn apply_selection(dir: &str, before: &Snapshot, selected: &[usize], message: Option<&str>) -> Result<()> {
    write(dir, before, &selected.iter().map(|&i| (i, Pick::File)).collect(), message).map(|_| ())
}

struct Plan<'a> {
    files: Vec<&'a Change>,
    partial: HashMap<String, hunks::Image>,
}

impl<'a> Plan<'a> {
    fn new(dir: &str, before: &'a Snapshot, selected: &Selection, discard: bool) -> Result<Self> {
        let wanted = selected.keys().filter_map(|&i| before.files.get(i).map(|f| f.path.as_str())).collect();
        let fresh = inspect_paths(dir, Some(&wanted))?;
        ensure!(!selected.is_empty() && fresh.same_base(before), "{STALE}");
        let current: HashMap<_, _> = fresh.files.iter().map(|f| (&f.path, f)).collect();
        let mut files = Vec::new();
        let mut partial = HashMap::new();
        for (&i, pick) in selected {
            let f = before.files.get(i).context(STALE)?;
            ensure!(f.selectable() && current.get(&f.path) == Some(&f), "{STALE}");
            if matches!(pick, Pick::Hunks { .. }) {
                partial.insert(f.path.clone(), hunks::image(dir, f, pick, discard)?);
            }
            files.push(f);
        }
        Ok(Self { files, partial })
    }

    // Only whole files can go through add or restore. A path with selected
    // hunks always gets its two separately computed blobs instead.
    fn paths(&self, view: &OpView, skip: &str) -> Result<Option<String>> {
        let mut names = Vec::new();
        for f in self.files.iter().filter(|f| f.status != skip && !self.partial.contains_key(&f.path)) {
            names.extend_from_slice(f.path.as_bytes());
            names.push(0);
        }
        if names.is_empty() {
            return Ok(None);
        }
        let spec = view.dir.join("selection");
        fs::write(&spec, names)?;
        Ok(Some(format!("--pathspec-from-file={}", spec.display())))
    }

    fn tree(&self, view: &OpView, before: &Snapshot) -> Result<String> {
        let index = view.dir.join("selected-index");
        let private = |args: &[&str]| -> Result<String> {
            let mut cmd = local(view, args);
            cmd.env("GIT_INDEX_FILE", &index);
            Ok(String::from_utf8(output(cmd)?)?.trim_end_matches('\n').to_owned())
        };
        private(&["read-tree", &before.head])?;
        if let Some(spec) = self.paths(view, "")? {
            private(&["add", "-A", "--pathspec-file-nul", &spec])?;
        }
        for (path, image) in &self.partial {
            hunks::put(view, &index, path, &image.target)?;
        }
        let tree = private(&["write-tree"])?;
        ensure!(tree != private(&["rev-parse", "HEAD^{tree}"])?, "The selection has no net change.");
        let changed = private(&["diff", "--cached", "--name-only", "--no-renames", "-z", &before.head, "--"])?;
        let actual: HashSet<_> = changed.split_terminator('\0').collect();
        ensure!(
            actual.len() == self.files.len() && self.files.iter().all(|f| actual.contains(f.path.as_str())),
            "Select only files with a net change."
        );
        Ok(tree)
    }
}

pub(super) fn write(dir: &str, before: &Snapshot, selected: &Selection, message: Option<&str>) -> Result<Option<Discard>> {
    let view = op_view(dir)?;
    let git = &view.repo.git_dir;
    ensure_no_operation(git)?;
    let index = git.join("index");
    let lock = git.join("index.lock");
    let mut locked = fs::OpenOptions::new().write(true).create_new(true).mode(0o600).open(&lock).context("The Git index is busy. Try again.")?;
    let mut published = false;
    let result = (|| -> Result<Option<Discard>> {
        let mut original = fs::OpenOptions::new().read(true).custom_flags(libc::O_NOFOLLOW | libc::O_NONBLOCK).open(&index)?;
        ensure!(original.metadata()?.is_file(), "Expected a regular Git index.");
        std::io::copy(&mut original, &mut locked)?;
        drop(locked);
        let plan = Plan::new(dir, before, selected, message.is_none())?;
        let files = &plan.files;
        ensure!(fs::read(git.join("HEAD"))? == view.head && view.repo.work == fs::canonicalize(dir)?, "{STALE}");
        for (path, image) in &plan.partial {
            hunks::put(&view, &lock, path, &image.index)?;
        }
        let restore = |source: &str, skip: &str| -> Result<()> {
            if let Some(spec) = plan.paths(&view, skip)? {
                let mut cmd = local(&view, &["restore", "--staged", "--source", source, "--pathspec-file-nul", &spec]);
                cmd.env("GIT_INDEX_FILE", &lock);
                output(cmd)?;
            }
            Ok(())
        };
        if let Some(message) = message {
            let tree = plan.tree(&view, before)?;
            // Sign just this tree in the sanitized host view, before publishing either the ref or index.
            let args = ["-c", "user.useConfigOnly=true", "commit-tree", "-S", &tree, "-p", &before.head, "-m", message];
            let signed = output(local(&view, &args)).context("Could not sign the commit. Check this Mac’s Git name, email and signing key.")?;
            let commit = String::from_utf8(signed)?;
            let commit = commit.trim_end();
            restore(commit, "D ")?;
            let root = File::open(dir)?;
            for f in files {
                ensure!(fingerprint(&root, &f.path, &f.status).ok() == f.fingerprint, "{STALE}");
            }
            ensure!(fs::read(git.join("HEAD"))? == view.head, "{STALE}");
            output(local(&view, &["update-ref", &before.branch, commit, &before.head]))?;
            fs::rename(&lock, &index).context("Commit created. Git could not update staging.")?;
        } else {
            let tracked = files.iter().any(|f| f.status != "??");
            let root = File::open(dir)?;
            // Move the actual files aside before restoring. If an editor saved
            // during the review, even after the last check, keep its version.
            let backup = super::root()?.join(format!(
                "undo-{}-{}",
                std::time::SystemTime::now().duration_since(std::time::UNIX_EPOCH)?.as_nanos(),
                std::process::id()
            ));
            fs::DirBuilder::new().mode(0o700).create(&backup)?;
            let info = match undo::prepare(&view, &backup, before, &plan, &lock) {
                Ok(info) => info,
                Err(err) => {
                    // No file has moved yet.
                    let _ = fs::remove_dir_all(&backup);
                    return Err(err);
                }
            };
            let displaced = backup.join("files");
            fs::create_dir(&displaced)?;
            let saved = File::open(&displaced)?;
            let mut staged = None;
            let discard = (|| -> Result<()> {
                for f in files {
                    ensure!(fingerprint(&root, &f.path, &f.status).ok() == f.fingerprint, "{STALE}");
                    if matches!(f.status.as_str(), " D" | "D " | "MD") {
                        continue;
                    }
                    let (dir, name) = parent(&root, &f.path)?;
                    let dest = displaced.join(&f.path);
                    fs::create_dir_all(dest.parent().context(STALE)?)?;
                    renameat(&dir, name, &saved, f.path.as_str())?;
                    ensure!(fingerprint(&saved, &f.path, &f.status).ok() == f.fingerprint, "{STALE}");
                }
                ensure!(
                    fs::read(git.join("HEAD"))? == view.head
                        && output(local(&view, &["rev-parse", "HEAD"]))? == format!("{}\n", before.head).as_bytes(),
                    "{STALE}"
                );
                if tracked {
                    // A save to an already displaced path must survive the restore.
                    for f in files.iter().filter(|f| f.status != "??") {
                        fingerprint(&root, &f.path, " D")?;
                    }
                    restore(&before.head, "??")?;
                    if files.iter().any(|f| !f.status.starts_with([' ', '?'])) {
                        let mut cmd = local(&view, &staged_args(&before.head));
                        cmd.env("GIT_INDEX_FILE", &lock);
                        staged = output(cmd).ok();
                    }
                    undo::publish(&info, &backup, &root)?;
                    fs::rename(&lock, &index)?;
                } else {
                    fs::remove_file(&lock)?;
                }
                published = true;
                for f in files {
                    if !matches!(f.status.as_str(), " D" | "D " | "MD") {
                        ensure!(fingerprint(&saved, &f.path, &f.status).ok() == f.fingerprint, "{STALE}");
                    }
                }
                undo::finish(&info, &backup, &root)
            })();
            discard.with_context(|| format!("Discard stopped. Files it moved are in {}", backup.display()))?;
            let partial = match info.files.as_slice() {
                [(f, hash)] if plan.partial.contains_key(&f.path) => Some((f.path.clone(), *hash)),
                _ => None,
            };
            return Ok(Some(Discard { folder: backup, staged, partial }));
        }
        Ok(None)
    })();
    if result.is_err() && !published {
        let _ = fs::remove_file(lock);
    }
    result
}

/// The exact tree the Commit button would write, without adjacent lines,
/// hunk function names or object IDs that can describe other work.
pub fn draft_patch(dir: &str, before: &Snapshot, selected: &Selection) -> Result<String> {
    let view = op_view(dir)?;
    let plan = Plan::new(dir, before, selected, false)?;
    // A draft can be cancelled or contain a protected file. Keep new
    // objects out of the project's store, even if the draft is rejected.
    let objects = view.dir.join("objects");
    fs::rename(&objects, view.dir.join("original-objects"))?;
    fs::create_dir_all(objects.join("info"))?;
    fs::write(objects.join("info/alternates"), "../original-objects\n")?;
    let tree = plan.tree(&view, before)?;
    let mut cmd = local(
        &view,
        &[
            "diff",
            "--no-color",
            "--no-ext-diff",
            "--no-textconv",
            "--no-renames",
            "--unified=0",
            "--inter-hunk-context=0",
            &before.head,
            &tree,
            "--",
        ],
    );
    let mut child = cmd.stdin(Stdio::null()).stdout(Stdio::piped()).stderr(Stdio::null()).spawn()?;
    let mut bytes = Vec::new();
    const MAX: u64 = 64 * 1024;
    child.stdout.take().unwrap().take(MAX + 1).read_to_end(&mut bytes)?;
    let status = child.wait()?;
    ensure!(bytes.len() <= MAX as usize, "The selection is too large to summarize. Select fewer changes.");
    ensure!(status.success(), "Git could not read the selected changes.");
    let mut patch = String::new();
    for line in std::str::from_utf8(&bytes).context("Select text files to generate a message.")?.lines() {
        if line.starts_with("index ") {
            continue;
        }
        if line.starts_with("@@ ") {
            patch.push_str("@@");
        } else {
            patch.push_str(line);
        }
        patch.push('\n');
    }
    Plan::new(dir, before, selected, false)?;
    Ok(patch)
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::model::path_line;

    /// The files of a `git status -z` that lists each name as untracked.
    fn listed(names: &[&[u8]]) -> Vec<Change> {
        let rows: Vec<u8> = names.iter().flat_map(|name| [b"?? ".as_slice(), name, b"\0"].concat()).collect();
        paths(&rows, None, None).unwrap()
    }

    // A name that fails the check is shown as `path_line` shows it in the other diff views, and
    // stays without a fingerprint, so it is never staged, discarded or opened.
    #[test]
    fn an_unsafe_name_is_shown_as_the_diff_views_show_it_and_stays_read_only() {
        let files = listed(&[b"notes/to\ndo.txt", b"caf\xe9.txt", b"caf\xe8.txt"]);
        let shown: Vec<_> = files.iter().map(|f| path_line(f.shown())).collect();
        assert_eq!(shown, ["notes/to\u{240a}do.txt", "caf\u{fffd}.txt", "caf\u{fffd}.txt"]);
        assert!(files.iter().all(|f| !f.selectable()));
        // Its diff area says the name is the reason, without repeating the name.
        let why = files[0].read_only_why().unwrap();
        assert!(why.contains("name") && why.contains("Rename") && !why.contains("large") && !why.contains("do.txt"), "{why}");
        // Two names that read the same are still two rows, and no key is a real file's path.
        assert_ne!(files[1].path, files[2].path);
        assert!(files.iter().all(|f| f.path.starts_with('\0') && !safe_path(&f.path)));
        // A real file named as the old escaped text stays its own row.
        let both = listed(&[b"to\\ndo.txt", b"to\ndo.txt"]);
        assert_eq!(both.len(), 2);
        assert_eq!((both[0].shown(), both[0].unsafe_name.is_none()), ("to\\ndo.txt", true));
    }

    // A file read only for another reason keeps the general sentence; one that can be acted on has none.
    #[test]
    fn a_file_read_only_for_its_kind_keeps_the_general_sentence() {
        let mut files = listed(&[b"big.bin"]);
        assert_eq!(files[0].read_only_why(), Some("Read only. This file is large, conflicted, or not a regular file."));
        files[0].set_demo_content("x");
        assert_eq!(files[0].read_only_why(), None);
    }

    // A reordering character passes the check; the row still draws it as U+FFFD.
    #[test]
    fn a_reordering_character_is_drawn_as_a_replacement() {
        let files = listed(&["evil\u{202e}gnp.exe".as_bytes()]);
        assert_eq!((files[0].path.as_str(), files[0].unsafe_name.is_none()), ("evil\u{202e}gnp.exe", true));
        assert_eq!(path_line(files[0].shown()), "evil\u{fffd}gnp.exe");
    }
}
