//! The one way the app runs git on a project, a fork or a worktree.
//!
//! A box binds its project's `.git` read-write, so an agent can write hooks and repository config
//! that name programs: `core.fsmonitor`, `core.sshCommand`, `credential.helper`, `core.askPass`,
//! a pager, filter, diff and merge drivers (under any name an in-tree `.gitattributes` picks),
//! `remote.<name>.uploadpack`, `core.gitProxy`, and whatever git adds next. A person's click, or a
//! background reader, would run that program on the Mac, outside the sandbox. No list of `-c`
//! overrides covers names an agent makes up, so git here never reads the repository's own config
//! or hooks at all, as with coop's own host git (internal/forkspace/gitview.go): `GIT_DIR` is a
//! coop-owned view of the repository. Its `config` (and `config.worktree`) is coop's projection of
//! the repository's through an allowlist of data (layout, remotes, branch tracking, identity, sparse
//! checkout); `objects`, `refs`, `packed-refs`, `shallow`, `lfs`, the reflogs, `info/exclude` and
//! `info/sparse-checkout` link to the real ones; `HEAD` is a copy; the index is the real one by
//! `GIT_INDEX_FILE`; there is no `hooks` or `info/attributes`. Every link is checked first: a store
//! entry that is itself a link into another place is refused, as forkspace's checkStoreLinks does.
//!
//! The person's own system and global config are theirs and are read: identity, signing, their
//! credential helper and ssh setup keep working. Commands that reach a remote or move the checkout
//! (`op`) get the global config as git reads it for the real repository, so an `includeIf
//! "gitdir:…"` the person keeps for a folder of work repositories still applies. Hooks are off for
//! every command, the person's global ones too: a relative `core.hooksPath` names a folder in the
//! agent-writable checkout. Readers also reach no remote at all, so a partial clone's missing
//! object is never fetched.
//!
//! Views live beside coop's own, under `$COOP_GITVIEW_ROOT` or `<state>/coop/gitviews`, in `app/`:
//! coop keeps that folder out of every box.

pub mod checkout;
pub mod pull_request;

use std::collections::HashMap;
use std::collections::hash_map::DefaultHasher;
use std::hash::{Hash, Hasher};
use std::io::{Read, Write};
use std::os::unix::fs::{DirBuilderExt, MetadataExt, OpenOptionsExt};
use std::path::{Path, PathBuf};
use std::process::{Command, Stdio};
use std::sync::atomic::{AtomicU64, Ordering};
use std::sync::{Arc, Mutex, OnceLock};
use std::time::{Duration, Instant};

/// Settings for every command, above all config. Hooks and the file monitor never run; nothing
/// packs refs, prunes, writes a commit graph or runs maintenance; and the submodule settings, with
/// `submodules_off`, keep git out of a submodule. The last three keep a person's own settings from
/// changing the shape of a diff the app parses: paths without `a/` and `b/`, blank context lines
/// printed empty, and gpg's lines ahead of a commit's message.
const PINS: [(&str, &str); 18] = [
    ("core.hooksPath", "/dev/null"),
    ("core.fsmonitor", "false"),
    ("core.pager", "cat"),
    ("core.commitGraph", "false"),
    ("gc.auto", "0"),
    ("maintenance.auto", "false"),
    ("fetch.prune", "false"),
    ("fetch.writeCommitGraph", "false"),
    ("submodule.recurse", "false"),
    ("fetch.recurseSubmodules", "false"),
    ("push.recurseSubmodules", "no"),
    ("diff.ignoreSubmodules", "all"),
    ("diff.submodule", "short"),
    ("status.submoduleSummary", "false"),
    ("protocol.ext.allow", "never"),
    ("diff.noprefix", "false"),
    ("diff.suppressBlankEmpty", "false"),
    ("log.showSignature", "false"),
];

/// Where the verb is in `args`: after any `-c <setting>` pairs.
fn verb_at<S: AsRef<str>>(args: &[S]) -> usize {
    let mut at = 0;
    while args.get(at).is_some_and(|a| a.as_ref() == "-c") {
        at += 2;
    }
    at
}

/// `args` with the flag that keeps the command out of submodules. A submodule has a git dir and
/// config of its own, which no view covers, and git runs its `git status` or `git fetch` there for
/// a status, a diff or a fetch. The in-tree `.gitmodules` outranks the pinned settings for one
/// submodule (`submodule.<name>.ignore`, `fetchRecurseSubmodules`); only the command line outranks it.
fn submodules_off<S: AsRef<str>>(args: &[S]) -> Vec<String> {
    let mut out: Vec<String> = args.iter().map(|a| a.as_ref().to_string()).collect();
    let at = verb_at(&out);
    let flag = match out.get(at).map(String::as_str) {
        Some("status" | "diff") => "--ignore-submodules=all",
        Some("fetch" | "pull" | "push") => "--recurse-submodules=no",
        _ => return out,
    };
    out.insert(at + 1, flag.to_string());
    out
}

/// Variables from the app's own environment that would point git at another repository, or add
/// config of their own. The view sets the first three itself.
const LOCATORS: [&str; 16] = [
    "GIT_DIR",
    "GIT_WORK_TREE",
    "GIT_INDEX_FILE",
    "GIT_COMMON_DIR",
    "GIT_OBJECT_DIRECTORY",
    "GIT_ALTERNATE_OBJECT_DIRECTORIES",
    "GIT_NAMESPACE",
    "GIT_CEILING_DIRECTORIES",
    "GIT_DISCOVERY_ACROSS_FILESYSTEM",
    "GIT_CONFIG",
    "GIT_CONFIG_PARAMETERS",
    "GIT_CONFIG_COUNT",
    "GIT_SHALLOW_FILE",
    "GIT_REPLACE_REF_BASE",
    "GIT_GRAFT_FILE",
    "GIT_ATTR_SOURCE",
];

/// The repository a folder is in, as git finds it.
#[derive(Clone, Debug)]
struct Repo {
    /// The working tree's top folder.
    work: PathBuf,
    /// Its git dir: `.git`, `<common>/worktrees/<name>` for a linked worktree, or
    /// `<superproject git dir>/modules/<name>` for a submodule.
    git_dir: PathBuf,
    /// Where the objects, refs and config are.
    common: PathBuf,
    /// `git_dir`'s and `common`'s device and inode as `locate` proved them, through folder
    /// handles, before anything slower ran: what a write there must still open (`Dir::open_as`).
    git_id: (u64, u64),
    common_id: (u64, u64),
}

fn other(why: impl Into<String>) -> std::io::Error {
    std::io::Error::other(why.into())
}

/// A small file git keeps, read as git would but never waiting: a FIFO or a device fails at once,
/// and a file over `limit` is refused. `follow` is false for files git writes as plain files.
fn read_small(path: &Path, limit: u64, follow: bool) -> std::io::Result<Vec<u8>> {
    let flags = libc::O_NONBLOCK | if follow { 0 } else { libc::O_NOFOLLOW };
    let file = std::fs::OpenOptions::new().read(true).custom_flags(flags).open(path)?;
    let meta = file.metadata()?;
    if !meta.is_file() {
        return Err(other(format!("{} is not a file", path.display())));
    }
    if meta.len() > limit {
        return Err(other(format!("{} is larger than {limit} bytes", path.display())));
    }
    let mut data = Vec::new();
    file.take(limit + 1).read_to_end(&mut data)?;
    Ok(data)
}

const POINTER_LIMIT: u64 = 64 << 10;
const CONFIG_LIMIT: u64 = 4 << 20;
const HEAD_LIMIT: u64 = 64 << 10;

fn text_line(data: &[u8]) -> String {
    String::from_utf8_lossy(data).trim().to_string()
}

fn same_file(a: &Path, b: &Path) -> bool {
    match (std::fs::metadata(a), std::fs::metadata(b)) {
        (Ok(a), Ok(b)) => a.dev() == b.dev() && a.ino() == b.ino(),
        _ => false,
    }
}

/// Whether `path` is `dir` or inside it, compared by identity, so `/var` and `/private/var` agree.
fn within(path: &Path, dir: &Path) -> bool {
    path.ancestors().any(|p| same_file(p, dir))
}

fn redirect(dot: &Path, to: &Path) -> std::io::Error {
    other(format!("{} points at {}, which is not this folder's own git dir", dot.display(), to.display()))
}

/// Finds the repository `dir` is in, as forkspace's resolveGitDirs does. A `.git` folder is the
/// repository's own, and may not name a common dir. A `.git` file or link is followed and then
/// proven from the other end: a linked worktree's git dir sits in its repository's `worktrees/` and
/// names this folder back; a submodule's sits in the `modules/` of the repository above, whose
/// `core.worktree` names this folder. Anything else, another repository's `.git` among them, is
/// refused. `stores` also refuses links in the object and ref stores (`check_store_links`).
fn locate(dir: &Path, stores: bool) -> std::io::Result<Repo> {
    let start = std::fs::canonicalize(dir)?;
    for work in start.ancestors() {
        let dot = work.join(".git");
        let Ok(meta) = std::fs::symlink_metadata(&dot) else { continue };
        let repo = if meta.is_dir() {
            if std::fs::symlink_metadata(dot.join("commondir")).is_ok() {
                return Err(other(format!("{} names a common dir, which only a linked worktree's git dir has", dot.display())));
            }
            let id = (meta.dev(), meta.ino());
            Repo { work: work.to_path_buf(), git_dir: dot.clone(), common: dot.clone(), git_id: id, common_id: id }
        } else {
            // Every proof below reads through these handles, so a path the box flips between two
            // reads changes nothing that was already proven.
            let here = Dir::open(work)?;
            let git_dir = if meta.file_type().is_symlink() {
                std::fs::canonicalize(&dot)?
            } else {
                let pointer = text_line(&here.read(".git", POINTER_LIMIT)?);
                let target = pointer.strip_prefix("gitdir:").ok_or_else(|| other(format!("{} is not a git pointer", dot.display())))?;
                std::fs::canonicalize(work.join(target.trim()))?
            };
            #[cfg(test)]
            tests::between_proofs("open");
            let g = Dir::open(&git_dir).map_err(|_| redirect(&dot, &git_dir))?;
            #[cfg(test)]
            tests::between_proofs("opened");
            match g.read("commondir", POINTER_LIMIT) {
                Ok(common) => {
                    let common = std::fs::canonicalize(git_dir.join(text_line(&common)))?;
                    let c = Dir::open(&common)?;
                    check_linked_worktree(&here, &dot, &git_dir, &g, &c)?;
                    Repo { work: work.to_path_buf(), git_dir, common, git_id: g.id, common_id: c.id }
                }
                Err(e) if e.kind() == std::io::ErrorKind::NotFound => {
                    check_submodule(&here, &dot, &git_dir, &g)?;
                    Repo { work: work.to_path_buf(), git_dir: git_dir.clone(), common: git_dir, git_id: g.id, common_id: g.id }
                }
                Err(e) => return Err(e),
            }
        };
        if stores {
            check_store_links(&repo)?;
        }
        return Ok(repo);
    }
    Err(other(format!("{} is not in a git repository", dir.display())))
}

/// Only a linked worktree at this exact path can supply a main project.
/// Resolve relative pointers from their worktree and verify the backlink.
pub(crate) fn worktree_project(dir: &Path) -> Option<PathBuf> {
    if !std::fs::symlink_metadata(dir.join(".git")).ok()?.is_file() {
        return None;
    }
    let repo = locate(dir, false).ok()?;
    if repo.git_dir == repo.common || !same_file(dir, &repo.work) || repo.common.file_name()? != ".git" {
        return None;
    }
    repo.common.parent().map(Path::to_path_buf)
}

/// A folder a box can write in, held open while the window writes there. Each file is named
/// relative to the open folder and never reached through a link, so a link the box puts in the
/// folder's place, or in a file's, moves no write or removal anywhere else.
pub(crate) struct Held(Dir);

impl Held {
    pub(crate) fn open(path: &Path) -> std::io::Result<Held> {
        Dir::open(path).map(Held)
    }

    /// The folder `name` right in this one, made when it is not there.
    pub(crate) fn folder(&self, name: &str) -> std::io::Result<Held> {
        let c = Dir::name(name)?;
        // SAFETY: the name is a C string, and the folder's descriptor is open.
        if let Err(e) = self.0.at(|fd| unsafe { libc::mkdirat(fd, c.as_ptr(), 0o700) })
            && e.kind() != std::io::ErrorKind::AlreadyExists
        {
            return Err(e);
        }
        self.0.sub(name).map(Held)
    }

    /// A plain file of at most `limit` bytes.
    pub(crate) fn read(&self, name: &str, limit: u64) -> std::io::Result<Vec<u8>> {
        let data = self.0.read(name, limit)?;
        if data.len() as u64 > limit {
            return Err(other(format!("{name} grew past {limit} bytes while it was read")));
        }
        Ok(data)
    }

    /// Replaces the file `name` with `text`, unless it holds that already: written beside it
    /// under a name of its own, then renamed over it.
    pub(crate) fn put(&self, name: &str, text: &[u8]) -> std::io::Result<()> {
        if self.0.read(name, text.len() as u64).is_ok_and(|have| have == text) {
            return Ok(());
        }
        let new = format!(".{name}.{}.new", std::process::id());
        let _ = self.0.remove(&new);
        let mut file = self.0.openat(&new, libc::O_WRONLY | libc::O_CREAT | libc::O_EXCL, 0o600)?;
        let written = file.write_all(text).and_then(|_| file.flush());
        drop(file);
        match written.and_then(|_| self.0.rename(&new, name)) {
            Ok(()) => Ok(()),
            Err(e) => {
                let _ = self.0.remove(&new);
                Err(e)
            }
        }
    }

    pub(crate) fn remove(&self, name: &str) -> std::io::Result<()> {
        self.0.remove(name)
    }
}

/// A folder opened once, never through a link in its last part, whose files are then read,
/// locked, replaced and removed relative to it: a link the box puts in its place afterwards
/// moves none of that to another folder.
struct Dir {
    fd: std::fs::File,
    id: (u64, u64),
}

impl Dir {
    fn open(path: &Path) -> std::io::Result<Dir> {
        let fd = std::fs::OpenOptions::new().read(true).custom_flags(libc::O_DIRECTORY | libc::O_NOFOLLOW).open(path)?;
        let meta = fd.metadata()?;
        Ok(Dir { id: (meta.dev(), meta.ino()), fd })
    }

    /// `name`, a folder right in this one, opened as `open` opens one.
    fn sub(&self, name: &str) -> std::io::Result<Dir> {
        let fd = self.openat(name, libc::O_RDONLY | libc::O_DIRECTORY, 0)?;
        let meta = fd.metadata()?;
        Ok(Dir { id: (meta.dev(), meta.ino()), fd })
    }

    /// The folder `rel` below this one, each part opened with `sub`: no link, `.` or `..` on the way.
    fn below(&self, rel: &Path) -> std::io::Result<Dir> {
        let mut parts = rel.components().map(|c| match c {
            std::path::Component::Normal(n) => n.to_str().ok_or_else(|| other("a folder name is not text")),
            _ => Err(other(format!("{} is not a plain path below the folder", rel.display()))),
        });
        let mut at = self.sub(parts.next().ok_or_else(|| other("no folder named"))??)?;
        for part in parts {
            at = at.sub(part?)?;
        }
        Ok(at)
    }

    /// `open`, only if the folder is still the one whose device and inode are `id`.
    fn open_as(path: &Path, id: (u64, u64)) -> std::io::Result<Dir> {
        let d = Self::open(path)?;
        match d.id == id {
            true => Ok(d),
            false => Err(other(format!("{} changed while co:op read it", path.display()))),
        }
    }

    /// A name of a file right in this folder: never a path, `.` or `..`.
    fn name(name: &str) -> std::io::Result<std::ffi::CString> {
        if name.is_empty() || name.contains('/') || name == "." || name == ".." {
            return Err(other(format!("{name:?} is not a file name in this folder")));
        }
        std::ffi::CString::new(name).map_err(|_| other("a file name holds a NUL"))
    }

    /// `name` opened with `flags`, never through a link.
    fn openat(&self, name: &str, flags: libc::c_int, mode: libc::c_uint) -> std::io::Result<std::fs::File> {
        use std::os::fd::{AsRawFd, FromRawFd};
        let c = Self::name(name)?;
        // SAFETY: the folder's descriptor is open for as long as `self`, and `c` is a C string.
        let fd = unsafe { libc::openat(self.fd.as_raw_fd(), c.as_ptr(), flags | libc::O_NOFOLLOW | libc::O_CLOEXEC, mode) };
        if fd < 0 {
            return Err(std::io::Error::last_os_error());
        }
        // SAFETY: `openat` just returned this descriptor, and nothing else owns it.
        Ok(unsafe { std::fs::File::from_raw_fd(fd) })
    }

    /// `name`, read as `read_small` reads a file: a plain file of at most `limit` bytes.
    fn read(&self, name: &str, limit: u64) -> std::io::Result<Vec<u8>> {
        let file = self.openat(name, libc::O_RDONLY | libc::O_NONBLOCK, 0)?;
        let meta = file.metadata()?;
        if !meta.is_file() || meta.len() > limit {
            return Err(other(format!("{name} is not a file of at most {limit} bytes")));
        }
        let mut data = Vec::new();
        file.take(limit + 1).read_to_end(&mut data)?;
        Ok(data)
    }

    /// `stamp` of `name`, a link itself rather than what it names.
    fn stamp(&self, name: &str) -> Stamp {
        use std::os::fd::AsRawFd;
        let c = Self::name(name).ok()?;
        // SAFETY: `stat` is plain data that `fstatat` fills in, and `c` is a C string.
        let mut st: libc::stat = unsafe { std::mem::zeroed() };
        // SAFETY: as above; the folder's descriptor is open.
        if unsafe { libc::fstatat(self.fd.as_raw_fd(), c.as_ptr(), &mut st, libc::AT_SYMLINK_NOFOLLOW) } != 0 {
            return None;
        }
        Some((st.st_dev as u64, st.st_ino, st.st_size as u64, st.st_mtime, st.st_mtime_nsec))
    }

    fn at(&self, call: impl FnOnce(libc::c_int) -> libc::c_int) -> std::io::Result<()> {
        use std::os::fd::AsRawFd;
        match call(self.fd.as_raw_fd()) {
            0 => Ok(()),
            _ => Err(std::io::Error::last_os_error()),
        }
    }

    fn rename(&self, from: &str, to: &str) -> std::io::Result<()> {
        let (from, to) = (Self::name(from)?, Self::name(to)?);
        // SAFETY: both names are C strings, and the folder's descriptor is open.
        self.at(|fd| unsafe { libc::renameat(fd, from.as_ptr(), fd, to.as_ptr()) })
    }

    fn remove(&self, name: &str) -> std::io::Result<()> {
        let c = Self::name(name)?;
        // SAFETY: as for `rename`.
        self.at(|fd| unsafe { libc::unlinkat(fd, c.as_ptr(), 0) })
    }

    /// The folder this one sits in, through the folder's own `..`: its real parent, whatever path
    /// led here.
    fn parent(&self) -> std::io::Result<Dir> {
        use std::os::fd::{AsRawFd, FromRawFd};
        // SAFETY: the folder's descriptor is open, and the name is a C string.
        let fd = unsafe { libc::openat(self.fd.as_raw_fd(), c"..".as_ptr(), libc::O_RDONLY | libc::O_DIRECTORY | libc::O_NOFOLLOW | libc::O_CLOEXEC) };
        if fd < 0 {
            return Err(std::io::Error::last_os_error());
        }
        // SAFETY: `openat` just returned this descriptor, and nothing else owns it.
        let fd = unsafe { std::fs::File::from_raw_fd(fd) };
        let meta = fd.metadata()?;
        Ok(Dir { id: (meta.dev(), meta.ino()), fd })
    }

    /// The folder a relative path names from this one, one step at a time through handles: `..` is
    /// this folder's real parent, and no step follows a link.
    fn walk(&self, rel: &Path) -> std::io::Result<Dir> {
        let mut at: Option<Dir> = None;
        for part in rel.components() {
            let from = at.as_ref().unwrap_or(self);
            at = Some(match part {
                std::path::Component::CurDir => continue,
                std::path::Component::ParentDir => from.parent()?,
                std::path::Component::Normal(n) => from.sub(n.to_str().ok_or_else(|| other("a folder name is not text"))?)?,
                _ => return Err(other(format!("{} is not a relative path", rel.display()))),
            });
        }
        at.ok_or_else(|| other("no folder named"))
    }

    /// Whether `inner` is this folder or lies anywhere inside it, walking up from `inner`.
    fn holds(&self, inner: &Dir) -> bool {
        let mut at = match inner.parent() {
            _ if inner.id == self.id => return true,
            Ok(up) => up,
            Err(_) => return false,
        };
        for _ in 0..4096 {
            if at.id == self.id {
                return true;
            }
            match at.parent() {
                Ok(up) if up.id != at.id => at = up,
                _ => return false,
            }
        }
        false
    }
}

/// Whether `path`, as a git dir writes it (relative to the git dir `g`, or absolute), names the
/// folder `here`. A relative one is walked from `g` itself, so a link the box puts on the path
/// `g` was found by cannot move where its `..` lead.
fn names_here(g: &Dir, path: &Path, here: &Dir) -> bool {
    let reached = if path.is_absolute() { Dir::open(path) } else { g.walk(path) };
    reached.is_ok_and(|d| d.id == here.id)
}

/// A linked worktree's git dir `g` must be `<common>/worktrees/<name>`, and its `gitdir` backlink
/// must name the `.git` of `here`, this checkout. Both are proven through handles: `c`, opened from
/// the path `commondir` names, must hold `worktrees/<name>` and that folder must be `g`; the
/// backlink is read through `g`, and the folder it names must be `here` (`names_here`). The
/// backlink may be relative to the git dir (git 2.48's `worktree.useRelativePaths`). `c` must be
/// a repository (a `HEAD` file and an `objects` folder), and neither it nor `g` may lie inside
/// this checkout, which could otherwise prove itself.
fn check_linked_worktree(here: &Dir, dot: &Path, git_dir: &Path, g: &Dir, c: &Dir) -> std::io::Result<()> {
    let name = git_dir.file_name().and_then(|n| n.to_str()).ok_or_else(|| redirect(dot, git_dir))?;
    if git_dir.parent().and_then(Path::file_name).is_none_or(|n| n != "worktrees") || c.below(&Path::new("worktrees").join(name)).map(|d| d.id).ok() != Some(g.id) {
        return Err(redirect(dot, git_dir));
    }
    if here.holds(g) || here.holds(c) || c.read("HEAD", HEAD_LIMIT).is_err() || c.sub("objects").is_err() {
        return Err(redirect(dot, git_dir));
    }
    #[cfg(test)]
    tests::between_proofs("backlink");
    let back = PathBuf::from(text_line(&g.read("gitdir", POINTER_LIMIT)?));
    match back.file_name().is_some_and(|n| n == ".git") && back.parent().is_some_and(|p| names_here(g, p, here)) {
        true => Ok(()),
        false => Err(redirect(dot, git_dir)),
    }
}

/// A submodule's git dir must be in the `modules/` folder of the repository right above this
/// folder, and its `core.worktree` must name this folder back: a box can point at a sibling's git
/// dir, but not make the sibling's name its own folder. `git init --separate-git-dir` leaves the
/// same pointer with nothing proving whose it is, so it is refused too.
/// Proven through handles as `check_linked_worktree` is: `g` must be the folder reached from the
/// proven git dir of the repository above, down its `modules/`; its config is read through `g`, and
/// the folder `core.worktree` names must be `here`.
fn check_submodule(here: &Dir, dot: &Path, git_dir: &Path, g: &Dir) -> std::io::Result<()> {
    let parent = dot.parent().and_then(Path::parent).ok_or_else(|| redirect(dot, git_dir))?;
    let above = locate(parent, false).map_err(|_| redirect(dot, git_dir))?;
    let inside = [(&above.git_dir, above.git_id), (&above.common, above.common_id)].into_iter().any(|(base, id)| {
        git_dir.strip_prefix(base.join("modules")).is_ok_and(|rel| {
            Dir::open_as(base, id).and_then(|b| b.sub("modules")).and_then(|m| m.below(rel)).is_ok_and(|d| d.id == g.id)
        })
    });
    if !inside {
        return Err(redirect(dot, git_dir));
    }
    let mut worktree = None;
    for name in ["config", "config.worktree"] {
        let data = match g.read(name, CONFIG_LIMIT) {
            Err(e) if e.kind() == std::io::ErrorKind::NotFound => continue,
            read => read?,
        };
        for (key, value) in config_entries(&data, &root()?)? {
            if key == "core.worktree" {
                worktree = value;
            }
        }
    }
    match worktree {
        Some(back) if names_here(g, Path::new(&back), here) => Ok(()),
        _ => Err(redirect(dot, git_dir)),
    }
}

/// Refuses a link where git keeps the repository's objects and refs, as forkspace's
/// checkStoreLinks does: through a linked pack folder, refs, packed-refs, logs or index, git would
/// read another repository's store, or write the app's ref updates and reflog lines into whatever
/// file the link names. Alternates and single loose objects stay followed, as there.
fn check_store_links(repo: &Repo) -> std::io::Result<()> {
    let (g, c) = (&repo.git_dir, &repo.common);
    let stores = ["objects", "objects/info", "objects/pack", "refs", "reftable", "packed-refs", "shallow", "index", "lfs", "logs"];
    let mut paths: Vec<PathBuf> = stores.iter().chain(&["logs/HEAD"]).map(|n| c.join(n)).collect();
    paths.extend((0..256).map(|i| c.join(format!("objects/{i:02x}"))));
    if g != c {
        paths.extend(["index", "logs", "logs/HEAD", "info/sparse-checkout"].map(|n| g.join(n)));
    } else {
        paths.push(c.join("info/sparse-checkout"));
    }
    let linked = |path: &Path| std::fs::symlink_metadata(path).is_ok_and(|m| m.file_type().is_symlink());
    if let Some(path) = paths.iter().find(|p| linked(p)) {
        return Err(other(format!("{} is a link. co:op reads no repository whose files link elsewhere.", path.display())));
    }
    // HEAD may be the link into refs/ that old git wrote, never one that climbs out of it.
    if let Ok(target) = std::fs::read_link(g.join("HEAD"))
        && (!target.starts_with("refs") || target.components().any(|p| !matches!(p, std::path::Component::Normal(_))))
    {
        return Err(other(format!("{} is a link out of refs/", g.join("HEAD").display())));
    }
    let mut trees: Vec<PathBuf> = ["objects/pack", "refs", "logs", "reftable"].map(|n| c.join(n)).to_vec();
    if g != c {
        trees.extend(["refs", "logs"].map(|n| g.join(n)));
    }
    fn walk(dir: &Path) -> std::io::Result<()> {
        let Ok(entries) = std::fs::read_dir(dir) else { return Ok(()) };
        for entry in entries {
            let entry = entry?;
            let kind = entry.file_type()?;
            if kind.is_symlink() {
                return Err(other(format!("{} is a link. co:op reads no repository whose files link elsewhere.", entry.path().display())));
            }
            if kind.is_dir() {
                walk(&entry.path())?;
            }
        }
        Ok(())
    }
    trees.iter().try_for_each(|t| walk(t))
}

static ROOT: OnceLock<PathBuf> = OnceLock::new();

/// Puts the views under `path` instead of coop's state folder. A self-test calls it first, so it
/// writes nothing of the person's.
pub fn set_root(path: PathBuf) {
    let _ = ROOT.set(path);
}

/// Where the app's views are: `app/` in the folder coop keeps its own views in, which coop keeps
/// out of every box. A test binary uses a temporary folder, swept as the views are.
fn root() -> std::io::Result<PathBuf> {
    let base = ROOT.get_or_init(|| {
        let var = |k: &str| std::env::var(k).ok().filter(|v| !v.is_empty());
        if cfg!(test) {
            std::env::temp_dir().join("coop-gui-test-gitviews")
        } else if let Some(root) = var("COOP_GITVIEW_ROOT") {
            PathBuf::from(root)
        } else {
            let state = var("XDG_STATE_HOME").filter(|s| s.starts_with('/')).map(PathBuf::from);
            state.unwrap_or_else(|| PathBuf::from(var("HOME").unwrap_or_default()).join(".local/state")).join("coop/gitviews")
        }
    });
    let app = base.join("app");
    std::fs::DirBuilder::new().recursive(true).mode(0o700).create(&app)?;
    static SWEPT: OnceLock<()> = OnceLock::new();
    SWEPT.get_or_init(|| sweep(&app));
    Ok(app)
}

/// Removes the views nothing will use again: a command's, once the window that ran it has quit,
/// and a reader's, once its repository is gone (it is laid out again if the repository returns).
fn sweep(app: &Path) {
    for entry in std::fs::read_dir(app).into_iter().flatten().flatten() {
        if !entry.file_type().is_ok_and(|t| t.is_dir()) {
            continue;
        }
        let name = entry.file_name().to_string_lossy().into_owned();
        let gone = match name.strip_prefix("op-").or_else(|| name.strip_prefix("upstream-")).and_then(|r| r.split('-').next()) {
            // SAFETY: signal 0 only asks whether the process exists.
            Some(pid) => pid.parse::<i32>().is_ok_and(|pid| pid != std::process::id() as i32 && unsafe { libc::kill(pid, 0) } != 0),
            None => std::fs::read_link(entry.path().join("objects")).is_ok_and(|store| !store.exists()),
        };
        if gone {
            let _ = std::fs::remove_dir_all(entry.path());
        }
    }
}

/// `sweep` of the test root, for a test whose repositories are gone.
#[cfg(test)]
fn sweep_now() {
    if let Ok(app) = root() {
        sweep(&app);
    }
}

fn git() -> PathBuf {
    static GIT: OnceLock<PathBuf> = OnceLock::new();
    GIT.get_or_init(|| crate::live::find("git")).clone()
}

/// A bare git with none of the app's repository variables, and in a test none of the person's
/// config either.
fn plain_git() -> Command {
    let mut cmd = Command::new(git());
    for k in LOCATORS {
        cmd.env_remove(k);
    }
    cmd.env("PATH", crate::live::child_path()).env("NO_COLOR", "1").stdin(Stdio::null());
    #[cfg(test)]
    {
        cmd.env("GIT_CONFIG_NOSYSTEM", "1").env("GIT_CONFIG_GLOBAL", tests::person_config());
    }
    cmd
}

/// Runs a command that should take a moment, stopping it after `limit`.
pub(crate) fn output_within(cmd: Command, limit: Duration) -> std::io::Result<std::process::Output> {
    capped_output(cmd, limit, u64::MAX)
}

/// Reject a long reply without buffering the rest or waiting for the writer to exit.
pub(crate) fn capped_output(mut cmd: Command, limit: Duration, max: u64) -> std::io::Result<std::process::Output> {
    let mut child = cmd.stdout(Stdio::piped()).stderr(Stdio::null()).spawn()?;
    let pipe = child.stdout.take().expect("piped stdout");
    let (send, recv) = std::sync::mpsc::sync_channel(1);
    std::thread::spawn(move || {
        let mut data = Vec::new();
        let result = pipe.take(max.saturating_add(1)).read_to_end(&mut data).map(|_| data);
        let _ = send.send(result);
    });
    // Wait for output without polling a slow network command. The same
    // deadline covers a child that closes stdout before exiting.
    let started = Instant::now();
    if let Ok(stdout) = recv.recv_timeout(limit) {
        if stdout.as_ref().is_ok_and(|bytes| bytes.len() as u64 > max) {
            let _ = child.kill();
            let _ = child.wait();
            return Err(std::io::Error::new(std::io::ErrorKind::InvalidData, "Command output too large"));
        }
        loop {
            if let Some(status) = child.try_wait()? {
                return Ok(std::process::Output { status, stdout: stdout?, stderr: Vec::new() });
            }
            if started.elapsed() >= limit {
                break;
            }
            std::thread::sleep(Duration::from_millis(1));
        }
    }
    let _ = child.kill();
    let _ = child.wait();
    Err(std::io::Error::new(std::io::ErrorKind::TimedOut, format!("Command did not finish in {} seconds", limit.as_secs())))
}

/// `git config -z --list` records: each key, and its value unless it has none.
fn records(out: &[u8]) -> Vec<(String, Option<String>)> {
    out.split(|b| *b == 0)
        .filter(|r| !r.is_empty())
        .map(|r| {
            let r = String::from_utf8_lossy(r);
            match r.split_once('\n') {
                Some((k, v)) => (k.to_string(), Some(v.to_string())),
                None => (r.to_string(), None),
            }
        })
        .collect()
}

/// The repository config a command may see: data git needs to work on the repository, never a
/// program or a file to read. co:op's list (internal/forkspace/gitview_config.go), with three changes:
/// no `core.bare`, as the view always names the working tree; no `remote.<name>.prune`, so the
/// pinned `fetch.prune=false` holds; and what a person's checkout needs to behave as in a terminal:
/// sparse checkout, `remote.pushDefault`, and `url.<base>.insteadOf` rewrites (data like a remote's
/// url; `protocol.ext.allow` stays pinned to never).
fn trusted_key(key: &str) -> bool {
    let key = key.to_ascii_lowercase();
    let (section, rest) = key.split_once('.').unwrap_or((&key, ""));
    let (sub, name) = rest.rsplit_once('.').map_or((None, rest), |(s, n)| (Some(s), n));
    match (section, sub) {
        ("core", None) => matches!(
            name,
            "repositoryformatversion"
                | "filemode"
                | "logallrefupdates"
                | "ignorecase"
                | "precomposeunicode"
                | "symlinks"
                | "autocrlf"
                | "eol"
                | "safecrlf"
                | "sparsecheckout"
                | "sparsecheckoutcone"
        ),
        ("extensions", None) => !name.is_empty() && name.bytes().all(|b| b.is_ascii_lowercase() || b.is_ascii_digit()),
        ("remote", Some(_)) => matches!(name, "url" | "pushurl" | "fetch" | "push" | "mirror" | "tagopt"),
        ("remote", None) => name == "pushdefault",
        ("url", Some(_)) => matches!(name, "insteadof" | "pushinsteadof"),
        ("branch", Some(_)) => matches!(name, "remote" | "pushremote" | "merge" | "rebase"),
        ("user", None) => matches!(name, "name" | "email"),
        ("merge", None) => name == "conflictstyle",
        ("pull", None) => name == "rebase",
        ("push", None) => name == "default",
        ("index", None) => name == "sparse",
        _ => false,
    }
}

/// Whether a dropped key would have changed how a Fetch, Pull or Push reaches the remote, so a
/// failure can say the app did not use it.
fn transport_key(key: &str) -> bool {
    let key = key.to_ascii_lowercase();
    let remote_program = key.starts_with("remote.") && [".uploadpack", ".receivepack", ".proxy"].iter().any(|s| key.ends_with(s));
    key.starts_with("credential.")
        || key.starts_with("http.")
        || matches!(key.as_str(), "core.sshcommand" | "core.askpass" | "core.gitproxy")
        || remote_program
}

/// One config entry as a file's lines: its section header, then the name and the value. `None`
/// for a key git could not have printed.
fn entry(key: &str, value: Option<&str>) -> Option<String> {
    let (head, name) = key.rsplit_once('.')?;
    let header = match head.split_once('.') {
        Some((section, sub)) if !sub.contains(['\n', '\0']) => {
            format!("[{section} \"{}\"]", sub.replace('\\', "\\\\").replace('"', "\\\""))
        }
        Some(_) => return None,
        None => format!("[{head}]"),
    };
    let Some(value) = value else { return Some(format!("{header}\n\t{name}\n")) };
    let quoted = value.replace('\\', "\\\\").replace('"', "\\\"").replace('\t', "\\t").replace('\n', "\\n");
    Some(format!("{header}\n\t{name} = \"{quoted}\"\n"))
}

/// git's own parse of config bytes: one file, no includes, in a scratch folder of the app's.
fn config_entries(config: &[u8], scratch: &Path) -> std::io::Result<Vec<(String, Option<String>)>> {
    if config.iter().all(u8::is_ascii_whitespace) {
        return Ok(Vec::new());
    }
    static SEQ: AtomicU64 = AtomicU64::new(0);
    let copy = scratch.join(format!("config-{}-{}", std::process::id(), SEQ.fetch_add(1, Ordering::Relaxed)));
    std::fs::write(&copy, config)?;
    let mut cmd = plain_git();
    // Even to read one named file git looks for a repository from where it starts: it starts in
    // the app's own folder and stops there.
    cmd.args(["config", "--file"]).arg(&copy).args(["-z", "--list"]).current_dir(scratch);
    cmd.env("GIT_CEILING_DIRECTORIES", scratch.parent().unwrap_or(scratch));
    cmd.env("GIT_CONFIG_GLOBAL", "/dev/null").env("GIT_CONFIG_NOSYSTEM", "1");
    let out = output_within(cmd, Duration::from_secs(10));
    let _ = std::fs::remove_file(&copy);
    let out = out?;
    if !out.status.success() {
        return Err(other("git could not read the repository’s config"));
    }
    Ok(records(&out.stdout))
}

/// A config file through the allowlist, and the transport keys it dropped. A value with a control
/// character in it is dropped.
fn project(config: &[u8], scratch: &Path) -> std::io::Result<(Vec<u8>, Vec<String>)> {
    let (mut projected, mut dropped) = (String::new(), Vec::new());
    for (key, value) in config_entries(config, scratch)? {
        if !trusted_key(&key) || value.as_deref().is_some_and(|v| v.chars().any(|c| c < ' ' && c != '\t')) {
            if transport_key(&key) && !dropped.contains(&key) {
                dropped.push(key);
            }
            continue;
        }
        if key.eq_ignore_ascii_case("extensions.refstorage") && !value.as_deref().is_some_and(|v| v.eq_ignore_ascii_case("files")) {
            return Err(other("This repository keeps its refs in a reftable, which co:op cannot read."));
        }
        projected.extend(entry(&key, value.as_deref()));
    }
    Ok((projected.into_bytes(), dropped))
}

type RawConfigs = (Vec<u8>, Option<Vec<u8>>);

/// The repository's `config` and its worktree's `config.worktree`, read as plain files.
fn raw_configs(repo: &Repo) -> std::io::Result<RawConfigs> {
    let read = |path: PathBuf| match read_small(&path, CONFIG_LIMIT, false) {
        Err(e) if e.kind() == std::io::ErrorKind::NotFound => Ok(None),
        read => read.map(Some),
    };
    Ok((read(repo.common.join("config"))?.unwrap_or_default(), read(repo.git_dir.join("config.worktree"))?))
}

/// Writes the view's `config` and `config.worktree` from the repository's; returns the transport
/// keys they dropped.
fn write_configs(view: &Path, raw: &RawConfigs, app: &Path) -> std::io::Result<Vec<String>> {
    let (config, mut dropped) = project(&raw.0, app)?;
    write_whole(&view.join("config"), &config)?;
    match &raw.1 {
        Some(worktree) => {
            let (worktree, more) = project(worktree, app)?;
            write_whole(&view.join("config.worktree"), &worktree)?;
            dropped.extend(more.into_iter().filter(|k| !dropped.contains(k)).collect::<Vec<_>>());
        }
        None => match std::fs::remove_file(view.join("config.worktree")) {
            Err(e) if e.kind() != std::io::ErrorKind::NotFound => return Err(e),
            _ => {}
        },
    }
    Ok(dropped)
}

/// The person's global config as git reads it for this repository, includes resolved: an
/// `includeIf "gitdir:…"` then still matches, though git runs with the view as its git dir. The
/// includes themselves are left out, as their content is already in. `op` has read the real config
/// and HEAD without waiting before this, so neither is a FIFO; what git opens past them, a
/// `hasconfig:` include among them, is bounded by the time limit.
fn person_config(repo: &Repo, scratch: &Path) -> std::io::Result<Vec<u8>> {
    let mut cmd = plain_git();
    cmd.args(["config", "--global", "--includes", "-z", "--list"]).current_dir(scratch).env("GIT_DIR", &repo.git_dir);
    let out = output_within(cmd, Duration::from_secs(10))?;
    let mut flat = String::new();
    for (key, value) in records(&out.stdout) {
        let lower = key.to_ascii_lowercase();
        if lower == "include.path" || lower.starts_with("includeif.") && lower.ends_with(".path") {
            continue;
        }
        flat.extend(entry(&key, value.as_deref()));
    }
    Ok(flat.into_bytes())
}

/// Writes a file whole, so a git reading it at the same time sees the old bytes or the new.
fn write_whole(path: &Path, data: &[u8]) -> std::io::Result<()> {
    static SEQ: AtomicU64 = AtomicU64::new(0);
    let tmp = path.with_extension(format!("tmp-{}-{}", std::process::id(), SEQ.fetch_add(1, Ordering::Relaxed)));
    std::fs::write(&tmp, data)?;
    std::fs::rename(&tmp, path).inspect_err(|_| _ = std::fs::remove_file(&tmp))
}

/// Points `at` at `target`, unless it already does. What git left there instead goes.
fn link(at: &Path, target: &Path) -> std::io::Result<()> {
    match std::fs::symlink_metadata(at) {
        Ok(m) if m.file_type().is_symlink() && std::fs::read_link(at).is_ok_and(|t| t == target) => return Ok(()),
        Ok(m) if m.is_dir() => std::fs::remove_dir_all(at)?,
        Ok(_) => std::fs::remove_file(at)?,
        Err(e) if e.kind() == std::io::ErrorKind::NotFound => {}
        Err(e) => return Err(e),
    }
    std::os::unix::fs::symlink(target, at)
}

/// Lays a view out in `dir`, all but its config and HEAD. The repository's store was checked for
/// links first (`locate`). A reflog folder or `lfs` the repository lacks is not linked: git would
/// fail to write through a link to nothing, and keeps it in the view instead.
/// `reflogs` links the reflogs too, which a reader shows. A command that writes gets none: git
/// appends a reflog line through whatever file `logs/` names when it writes, and the store-link
/// check ran before the command waited on the network, so a link made meanwhile would get a line of
/// text the agent chose (a branch name, a name in the config).
fn layout(dir: &Path, repo: &Repo, reflogs: bool) -> std::io::Result<()> {
    for sub in ["logs", "info"] {
        std::fs::DirBuilder::new().recursive(true).mode(0o700).create(dir.join(sub))?;
    }
    let (c, g) = (&repo.common, &repo.git_dir);
    let mut links = vec![
        ("objects", c.join("objects")),
        ("refs", c.join("refs")),
        ("packed-refs", c.join("packed-refs")),
        ("shallow", c.join("shallow")),
        ("info/exclude", c.join("info/exclude")),
        ("info/sparse-checkout", g.join("info/sparse-checkout")),
    ];
    for (name, target) in [("logs/HEAD", g.join("logs/HEAD")), ("logs/refs", c.join("logs/refs")), ("lfs", c.join("lfs"))] {
        if (reflogs || name == "lfs") && target.parent().is_some_and(Path::is_dir) && (name == "logs/HEAD" || target.is_dir()) {
            links.push((name, target));
        }
    }
    for (name, target) in links {
        link(&dir.join(name), &target)?;
    }
    Ok(())
}

/// `plain_git` with the pinned settings, and with replacement objects ignored.
fn pinned() -> Command {
    let mut cmd = plain_git();
    cmd.env("GIT_NO_REPLACE_OBJECTS", "1").env("GIT_CONFIG_COUNT", PINS.len().to_string());
    for (n, (key, value)) in PINS.iter().enumerate() {
        cmd.env(format!("GIT_CONFIG_KEY_{n}"), key).env(format!("GIT_CONFIG_VALUE_{n}"), value);
    }
    cmd
}

/// A command in `dir` under the view at `view`.
fn command_in(view: &Path, repo: &Repo, dir: &Path) -> Command {
    let mut cmd = pinned();
    cmd.current_dir(dir).env("GIT_DIR", view).env("GIT_WORK_TREE", &repo.work).env("GIT_INDEX_FILE", repo.git_dir.join("index"));
    cmd
}

/// A reader's view: kept per repository and brought up to date before each command, which costs
/// reading a few small files; the config is parsed again only when its bytes change.
struct View {
    dir: PathBuf,
    config: Option<RawConfigs>,
    head: Option<Vec<u8>>,
}

fn reader_view(repo: &Repo) -> std::io::Result<PathBuf> {
    static VIEWS: OnceLock<Mutex<HashMap<PathBuf, Arc<Mutex<View>>>>> = OnceLock::new();
    let app = root()?;
    let view = {
        let mut views = VIEWS.get_or_init(Default::default).lock().unwrap_or_else(|e| e.into_inner());
        let mut hasher = DefaultHasher::new();
        repo.git_dir.hash(&mut hasher);
        let dir = app.join(format!("{:016x}", hasher.finish()));
        views.entry(repo.git_dir.clone()).or_insert_with(|| Arc::new(Mutex::new(View { dir, config: None, head: None }))).clone()
    };
    let mut view = view.lock().unwrap_or_else(|e| e.into_inner());
    let refresh = || -> std::io::Result<(RawConfigs, Vec<u8>)> {
        layout(&view.dir, repo, true)?;
        let config = raw_configs(repo)?;
        if view.config.as_ref() != Some(&config) || !view.dir.join("config").is_file() {
            write_configs(&view.dir, &config, &app)?;
        }
        let head = read_small(&repo.git_dir.join("HEAD"), HEAD_LIMIT, true)?;
        if view.head.as_ref() != Some(&head) || !view.dir.join("HEAD").is_file() {
            write_whole(&view.dir.join("HEAD"), &head)?;
        }
        Ok((config, head))
    };
    match refresh() {
        Ok((config, head)) => (view.config, view.head) = (Some(config), Some(head)),
        Err(e) => {
            (view.config, view.head) = (None, None);
            return Err(e);
        }
    }
    Ok(view.dir.clone())
}

/// A command that only reads, in `dir`: it takes no optional locks, so the real index is never
/// refreshed under an agent's feet, asks nothing, and reaches no remote.
pub fn reader(dir: &str, args: &[&str]) -> std::io::Result<Command> {
    let repo = locate(Path::new(dir), true)?;
    let view = reader_view(&repo)?;
    let mut cmd = command_in(&view, &repo, Path::new(dir));
    cmd.args(submodules_off(args)).env("GIT_OPTIONAL_LOCKS", "0").env("GIT_TERMINAL_PROMPT", "0").env("GIT_ALLOW_PROTOCOL", "none");
    Ok(cmd)
}

/// What a reader prints, when it succeeds.
pub fn read(dir: &str, args: &[&str]) -> Option<String> {
    let out = output_within(reader(dir, args).ok()?, crate::live::LOCAL_GIT).ok()?;
    out.status.success().then(|| crate::live::output_text(out.stdout))
}

/// Whether the repository `dir` is in is a partial clone: git marks each pack fetched from a
/// promisor remote with a `.promisor` file.
pub fn partial_clone(dir: &str) -> bool {
    let Ok(repo) = locate(Path::new(dir), false) else { return false };
    let mut packs = std::fs::read_dir(repo.common.join("objects/pack")).into_iter().flatten().flatten();
    packs.any(|p| p.path().extension().is_some_and(|e| e == "promisor"))
}

/// The person's global config value for `key`, read from no repository.
pub fn global(key: &str) -> Option<String> {
    let mut cmd = plain_git();
    cmd.args(["config", "--global", key]).current_dir("/").env("GIT_CEILING_DIRECTORIES", "/");
    let out = output_within(cmd, Duration::from_secs(10)).ok()?;
    out.status.success().then(|| String::from_utf8_lossy(&out.stdout).trim().to_string()).filter(|v| !v.is_empty())
}

/// Whether the person signs commits, by coop's own rule (`forkspace.WantsSigning`): their GLOBAL
/// `commit.gpgsign`, never a repository's config, which an agent can write to turn signing on.
pub fn signing() -> crate::model::Signing {
    let read = |args: &[&str]| {
        let mut cmd = plain_git();
        cmd.args(["config", "--global", "--includes"]).args(args).current_dir("/").env("GIT_CEILING_DIRECTORIES", "/");
        let out = output_within(cmd, Duration::from_secs(10)).ok()?;
        out.status.success().then(|| String::from_utf8_lossy(&out.stdout).trim().to_string()).filter(|v| !v.is_empty())
    };
    if read(&["--bool", "--get", "commit.gpgsign"]).as_deref() == Some("true") {
        crate::model::Signing::Always
    } else if read(&["--get", "user.signingkey"]).is_some() {
        crate::model::Signing::Key
    } else {
        crate::model::Signing::Never
    }
}

/// A git command the app runs for the person: a Fetch, a Pull, a Push. Its view is its own and
/// lives as long as this does; dropping it finishes the command's work in the real repository.
pub struct Run {
    pub command: Command,
    view: Option<OpView>,
}

impl Run {
    /// A command that is not git, which needs nothing kept.
    pub fn plain(command: Command) -> Run {
        Run { command, view: None }
    }

    /// Runs the command and waits for it, then ends its work in the repository, which carries HEAD
    /// back. One that never ends is stopped, and fails with the reason on its stderr.
    pub fn output(self) -> std::io::Result<std::process::Output> {
        let Run { command, view } = self;
        let out = crate::live::pressed_git(command);
        drop(view);
        out
    }

    /// A config value as this command sees it: the person's settings, the repository's data.
    pub fn config(&self, key: &str) -> Option<String> {
        let view = self.view.as_ref()?;
        let out = output_within(view.command(&["config", "--get", key]), Duration::from_secs(10)).ok()?;
        out.status.success().then(|| String::from_utf8_lossy(&out.stdout).trim().to_string()).filter(|v| !v.is_empty())
    }

    /// Undoes a rebase or merge the command stopped part-way through, and says how that went.
    pub fn undo(&self) -> Option<Undone> {
        self.view.as_ref().and_then(OpView::undo)
    }

    /// The keys of the repository's own config that would have changed how git reaches the remote,
    /// and that this command does not use.
    pub fn dropped(&self) -> &[String] {
        self.view.as_ref().map_or(&[], |v| &v.dropped)
    }
}

/// A file's identity and change time, to tell whether it was replaced or written meanwhile.
type Stamp = Option<(u64, u64, u64, i64, i64)>;

fn stamp(path: &Path) -> Stamp {
    std::fs::symlink_metadata(path).ok().map(|m| (m.dev(), m.ino(), m.size(), m.mtime(), m.mtime_nsec()))
}

/// The transports a command for the person may use. A local path, `file://`, or a `<name>::`
/// remote helper runs git or a program on this Mac in a folder the box can write: a push there runs
/// that repository's hooks, and git's receive-pack drops the pins that would stop them.
const NETWORK: &str = "https:http:ssh:git";

/// What a failed command says when git refused a transport outside `NETWORK`.
pub const LOCAL_REMOTE: &str = "co:op uses only https, ssh or git remotes. Use a terminal for a local path.";

/// The transports a clone may use: an address a person pastes reaches a server, never a program
/// or a folder on this Mac. Redirects and the address's own scheme are held to it by git.
const CLONE: &str = "https:ssh";

/// Why the app does not clone an address, for the notice under its field.
pub const CLONE_ONLY: &str = "Use an https or ssh address, such as https://host/team/app.git";

/// The address a clone may use, or why not. Only `https://`, `ssh://` and the `user@host:path`
/// form pass. Nothing that starts with `-` passes, so it is never read as an option, and no
/// password or token passes, so none is written to the new repository's config.
pub fn clone_url(url: &str) -> Result<String, &'static str> {
    let url = url.trim();
    if url.is_empty() {
        return Err("Paste the repository’s address.");
    }
    if url.starts_with('-') || url.chars().any(|c| c.is_whitespace() || c.is_control()) {
        return Err("The address cannot start with - or hold a space or a line break.");
    }
    if url.contains("::") {
        return Err(CLONE_ONLY);
    }
    let secret = "The address holds a password or a token. Paste it without them. Git gets them from this Mac’s saved sign-in.";
    let (user, host, path) = match url.split_once("://") {
        Some((scheme, rest)) => {
            let https = scheme.eq_ignore_ascii_case("https");
            if !https && !scheme.eq_ignore_ascii_case("ssh") {
                return Err(CLONE_ONLY);
            }
            let (authority, path) = rest.split_once('/').unwrap_or((rest, ""));
            let (user, host) = match authority.rsplit_once('@') {
                // A name before the host is a token on https, and a password after a colon on ssh.
                Some(_) if https => return Err(secret),
                Some((user, host)) => (Some(user), host),
                None => (None, authority),
            };
            (user, host, path)
        }
        // git@host:team/app: a colon before any slash, and a user before the host.
        None => {
            let Some((place, path)) = url.split_once(':') else { return Err(CLONE_ONLY) };
            let Some((user, host)) = place.split_once('@').filter(|_| !place.contains('/')) else { return Err(CLONE_ONLY) };
            (Some(user), host, path)
        }
    };
    if user.is_some_and(|u| u.contains(':')) {
        return Err(secret);
    }
    if !ends_ok(user, host, path) {
        return Err(CLONE_ONLY);
    }
    if path.trim_matches('/').is_empty() {
        return Err("The address names a server but no repository on it.");
    }
    Ok(url.to_string())
}

/// Whether an address's user, host and path are what git passes to ssh as they are: none starts
/// with `-`, which ssh would read as an option such as `-oProxyCommand`, and the host is a host.
fn ends_ok(user: Option<&str>, host: &str, path: &str) -> bool {
    // A `-`, also inside an IPv6 host's brackets or written `%2D`, which git decodes.
    let dash = |s: &str| {
        let s = s.trim_start_matches('[');
        s.starts_with('-') || s.get(..3).is_some_and(|p| p.eq_ignore_ascii_case("%2d"))
    };
    !user.is_some_and(|u| u.is_empty() || dash(u)) && !host.is_empty() && !dash(host) && !host.contains('@') && !dash(path.trim_start_matches('/'))
}

/// The folder name a clone of `url` takes by default: its last part, without `.git`.
pub fn clone_name(url: &str) -> String {
    let last = url.trim().trim_end_matches('/').rsplit(['/', ':']).next().unwrap_or("");
    last.strip_suffix(".git").unwrap_or(last).to_string()
}

/// `git clone` of `url` into `into`, an empty folder the app has just made. The pinned settings
/// hold (no hook runs, no submodule is fetched), only https and ssh are reachable, and the address
/// comes after `--`. The person's own settings apply, such as how they sign in.
pub fn clone(url: &str, into: &Path) -> std::io::Result<Command> {
    let url = clone_url(url).map_err(other)?;
    if std::fs::read_dir(into)?.next().is_some() {
        return Err(other(format!("{} is not empty", into.display())));
    }
    let parent = into.parent().ok_or_else(|| other("the folder has no parent"))?;
    let mut cmd = pinned();
    cmd.current_dir(parent).env("GIT_ALLOW_PROTOCOL", CLONE).env("GIT_CEILING_DIRECTORIES", parent);
    cmd.args(["clone", "--no-recurse-submodules", "--progress", "--"]).arg(url).arg(into);
    Ok(cmd)
}

/// How a checkout is after an update that stopped was undone.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Undone {
    /// The branch, the files and what was staged are as they were.
    Whole,
    /// The branch and the files are, and what was staged may not be.
    Unstaged,
    /// The uncommitted changes did not go back on. They are the newest stash.
    Stashed,
    /// Git could not undo it.
    Unfinished,
}

/// Runs a command for its effect alone. Whether it worked.
fn quiet(mut cmd: Command) -> bool {
    cmd.stdout(Stdio::null()).stderr(Stdio::null()).status().is_ok_and(|status| status.success())
}

struct OpView {
    dir: PathBuf,
    repo: Repo,
    cwd: PathBuf,
    dropped: Vec<String>,
    /// HEAD as copied in and `shallow` as it was: a change the command made is carried to the
    /// real repository only over the state it started from, in the folders `locate` proved.
    head: Vec<u8>,
    shallow: Stamp,
}

impl OpView {
    fn rebasing(&self) -> bool {
        self.dir.join("rebase-merge").exists() || self.dir.join("rebase-apply").exists()
    }

    fn unfinished(&self) -> bool {
        self.rebasing() || self.dir.join("MERGE_HEAD").exists()
    }

    fn command(&self, args: &[&str]) -> Command {
        let mut cmd = command_in(&self.dir, &self.repo, &self.cwd);
        cmd.args(submodules_off(args)).env("GIT_CONFIG_GLOBAL", self.dir.join("person.gitconfig")).env("GIT_ALLOW_PROTOCOL", NETWORK);
        cmd
    }

    /// Replaces `name` in the real git dir under git's own lock, so a git running there at the same
    /// time is never overwritten half-way; `still` is asked once the lock is held, and nothing is
    /// written unless the real file is still what the command started from. `d` is the folder,
    /// opened once and already checked to be the one the command started from (`Dir::open_as`);
    /// the lock, the write and the rename are relative to it, and the rename replaces a link in
    /// `name`'s place rather than writing where it points. The new file keeps the old one's
    /// permissions, never a setuid or setgid bit. Returns whether it was done.
    fn put(d: &Dir, name: &str, still: impl FnOnce(&Dir) -> bool, data: Option<&[u8]>) -> bool {
        use std::os::unix::fs::PermissionsExt;
        let lock = format!("{name}.lock");
        let Ok(mut file) = d.openat(&lock, libc::O_WRONLY | libc::O_CREAT | libc::O_EXCL, 0o600) else { return false };
        let mode = d.openat(name, libc::O_RDONLY | libc::O_NONBLOCK, 0).and_then(|f| f.metadata()).map_or(0o644, |m| m.mode() & 0o777);
        let done = match data {
            _ if !still(d) => Err(other("moved meanwhile")),
            Some(data) => file
                .set_permissions(std::fs::Permissions::from_mode(mode))
                .and_then(|()| file.write_all(data))
                .and_then(|()| d.rename(&lock, name)),
            None => match d.remove(name) {
                Err(e) if e.kind() != std::io::ErrorKind::NotFound => Err(e),
                _ => Ok(()),
            },
        };
        if done.is_err() || data.is_none() {
            let _ = d.remove(&lock);
        }
        done.is_ok()
    }

    /// Undoes a rebase or merge the command left unfinished, and says how the checkout is now.
    /// `None` when there was nothing to undo.
    fn undo(&self) -> Option<Undone> {
        if self.rebasing() {
            // Read first: the abort removes it. Which folder holds it depends on `rebase.backend`.
            let kept = ["rebase-merge/autostash", "rebase-apply/autostash"]
                .iter()
                .find_map(|name| read_small(&self.dir.join(name), HEAD_LIMIT, false).ok())
                .map(|id| String::from_utf8_lossy(&id).trim().to_string());
            quiet(self.command(&["rebase", "--abort"]));
            return Some(match kept {
                _ if self.rebasing() => Undone::Unfinished,
                Some(kept) => self.stage_again(&kept),
                None => Undone::Whole,
            });
        }
        if self.dir.join("MERGE_HEAD").exists() {
            quiet(self.command(&["merge", "--abort"]));
            return Some(if self.unfinished() { Undone::Unfinished } else { Undone::Whole });
        }
        None
    }

    /// Puts back what was staged before an undone update. Git sets uncommitted changes aside in a
    /// commit whose second parent is the index, and the abort brings back only the files: a file
    /// staged and then edited again would lose its staged version. The index alone is written, by
    /// path, so no file in the checkout changes. Like the abort it has no time limit: stopping it
    /// would leave the index locked.
    fn stage_again(&self, kept: &str) -> Undone {
        let id = matches!(kept.len(), 40 | 64) && kept.bytes().all(|b| b.is_ascii_hexdigit());
        let same_head = read_small(&self.dir.join("HEAD"), HEAD_LIMIT, false).is_ok_and(|head| head == self.head);
        if !id || !same_head {
            return Undone::Unstaged;
        }
        match output_within(self.command(&["rev-parse", "-q", "--verify", "refs/stash"]), Duration::from_secs(30)) {
            // Git could not bring the changes back and kept them as a stash.
            Ok(out) if String::from_utf8_lossy(&out.stdout).trim() == kept => Undone::Stashed,
            Ok(_) if quiet(self.command(&["reset", "-q", &format!("{kept}^2"), "--", ":/"])) => Undone::Whole,
            _ => Undone::Unstaged,
        }
    }

    /// Ends the command's work: a rebase or merge it left unfinished is undone, so the checkout is
    /// never left halfway with its state only here. Then what git wrote in the view rather than
    /// through its links goes to the real git dir: HEAD, unless the real one moved meanwhile;
    /// ORIG_HEAD and FETCH_HEAD, so a Pull can be undone in a terminal; and a `shallow` a fetch
    /// removed. Everything else git writes (refs, `packed-refs`, a new `shallow`, objects, reflog
    /// lines) goes through the links, as git's locks follow them.
    fn finish(&self) {
        self.undo();
        // The git dir and the common dir the command started from, or nothing is carried back.
        if let Ok(g) = Dir::open_as(&self.repo.git_dir, self.repo.git_id) {
            if let Ok(head) = read_small(&self.dir.join("HEAD"), HEAD_LIMIT, false)
                && head != self.head
            {
                Self::put(&g, "HEAD", |d: &Dir| d.read("HEAD", HEAD_LIMIT).is_ok_and(|real| real == self.head), Some(&head));
            }
            for name in ["ORIG_HEAD", "FETCH_HEAD"] {
                if let Ok(data) = read_small(&self.dir.join(name), 64 << 20, false) {
                    Self::put(&g, name, |_| true, Some(&data));
                }
            }
        }
        if std::fs::symlink_metadata(self.dir.join("shallow")).is_err()
            && self.shallow.is_some()
            && let Ok(common) = Dir::open_as(&self.repo.common, self.repo.common_id)
        {
            Self::put(&common, "shallow", |d: &Dir| d.stamp("shallow") == self.shallow, None);
        }
    }
}

impl Drop for OpView {
    fn drop(&mut self) {
        self.finish();
        let _ = std::fs::remove_dir_all(&self.dir);
    }
}

/// The git-lfs the person installed, if any.
fn lfs_program() -> Option<PathBuf> {
    #[cfg(test)]
    {
        tests::lfs_program()
    }
    #[cfg(not(test))]
    {
        Some(crate::live::find("git-lfs")).filter(|p| p.is_file())
    }
}

/// Whether the repository keeps files in Git LFS: an `lfs` folder, or a `filter=lfs` line in its
/// top `.gitattributes`.
fn uses_lfs(repo: &Repo) -> bool {
    repo.common.join("lfs").is_dir()
        || read_small(&repo.work.join(".gitattributes"), CONFIG_LIMIT, false)
            .is_ok_and(|a| String::from_utf8_lossy(&a).contains("filter=lfs"))
}

/// A command for the person, in `dir`: a view of its own, and the person's global config as it
/// applies to this repository. Only the commands the app runs are taken: fetch, pull, push, and
/// `git worktree remove`, which must run on the real git dir (see `remove_worktree`). Anything
/// that writes the repository's config (`push -u`, `worktree add`, `config`) would write it in the
/// view, where it is lost, so it is refused.
pub fn op<S: AsRef<str>>(dir: &str, args: &[S]) -> std::io::Result<Run> {
    let args: Vec<&str> = args.iter().map(AsRef::as_ref).collect();
    let at = verb_at(&args);
    let rest = &args[(at + 1).min(args.len())..];
    match args.get(at).copied() {
        Some("worktree") if rest.first() == Some(&"remove") => return remove_worktree(dir, &rest[1..]),
        Some("push") if rest.iter().any(|a| matches!(*a, "-u" | "--set-upstream")) => {
            return Err(other("co:op does not set an upstream. Push the branch once in a terminal first."));
        }
        Some("fetch" | "pull" | "push") => {}
        _ => return Err(other(format!("co:op does not run git {}", args.get(at).unwrap_or(&"")))),
    }
    let view = op_view(dir)?;
    let command = match args.get(at) {
        Some(&"push") if uses_lfs(&view.repo) => lfs_then_push(&view, &args, rest)?,
        _ => view.command(&args),
    };
    Ok(Run { command, view: Some(view) })
}

/// What the app does to a checkout's local branches.
#[derive(Clone, Debug, PartialEq)]
pub enum BranchOp {
    /// `git switch <name>`.
    Switch(String),
    /// `git switch -c <name>`: a new branch at the current commit.
    Create(String),
    /// `git branch -d <name>`, never forced.
    Delete(String),
    /// `git branch -D <name>`: only after the person was shown the commits it alone has and said yes.
    Destroy(String),
}

impl BranchOp {
    pub fn name(&self) -> &str {
        match self {
            BranchOp::Switch(name) | BranchOp::Create(name) | BranchOp::Delete(name) | BranchOp::Destroy(name) => name,
        }
    }

    /// The command as its menu row names it.
    pub fn command(&self) -> &'static str {
        match self {
            BranchOp::Switch(_) => "git switch",
            BranchOp::Create(_) => "git switch -c",
            BranchOp::Delete(_) => "git branch -d",
            BranchOp::Destroy(_) => "git branch -D",
        }
    }
}

/// The branch is checked out in another worktree of the repository.
pub const BRANCH_IN_WORKTREE: &str = "the branch is checked out in another worktree";

/// A checkout's local branches, as git names them, in git's order.
pub fn branches(dir: &str) -> Option<Vec<String>> {
    let out = read(dir, &["for-each-ref", "--format=%(refname:short)", "refs/heads/"])?;
    Some(out.lines().filter(|l| !l.is_empty()).map(str::to_string).collect())
}

/// How many commits of `branch` no other local branch holds, when git can say.
pub fn only_on(dir: &str, branch: &str) -> Option<usize> {
    if !branch_name_ok(branch) {
        return None;
    }
    let (tip, not) = (format!("refs/heads/{branch}"), format!("--exclude={branch}"));
    read(dir, &["rev-list", "--count", &tip, "--not", &not, "--branches", "--"])?.trim().parse().ok()
}

/// The checkout's HEAD changed while git switched, so the switch was not finished.
pub const HEAD_MOVED: &str = "fatal: the checkout’s HEAD moved while Git switched, so the files and the branch name no longer match. Run git status in a terminal";
/// An unfinished merge, rebase, cherry-pick, revert or bisect in the checkout.
pub const BRANCH_MID_OPERATION: &str = "the checkout has a merge, rebase or other Git operation that is not finished";
/// Another branch whose name differs only in letter case or accents.
pub const BRANCH_TWIN: &str = "another branch has the same name in other letter case, and this Mac’s file system cannot tell them apart. Use a terminal";

/// A switch to a branch, a new branch at the current commit, or a delete that is never forced, as
/// a command for the person in `dir` (see `op`): fixed arguments and one name `branch_name_ok`
/// takes. Git makes three of its own refusals from files the view does not hold, so they are made
/// here from the real ones: an operation that is not finished in this checkout, a branch another
/// worktree has checked out or is rebasing, and, on a file system that folds case, a name that
/// another branch's file answers to.
pub fn branch_op(dir: &str, op: &BranchOp) -> std::io::Result<Run> {
    let name = op.name();
    if !branch_name_ok(name) {
        return Err(other(ODD_NAME));
    }
    let view = op_view(dir)?;
    if checkout::ensure_no_operation(&view.repo.git_dir).is_err() {
        return Err(other(BRANCH_MID_OPERATION));
    }
    let listed = read(dir, &["for-each-ref", "--format=%(refname:short)", "refs/heads/"]).ok_or_else(|| other("Git could not list the branches"))?;
    let head = String::from_utf8_lossy(&view.head).trim().strip_prefix("ref: refs/heads/").map(str::to_string);
    let twin = listed.lines().chain(head.as_deref()).any(|b| b != name && same_file_name(b, name));
    if twin {
        return Err(other(BRANCH_TWIN));
    }
    if !matches!(op, BranchOp::Create(_)) && checked_out_elsewhere(&view.repo, name) {
        return Err(other(BRANCH_IN_WORKTREE));
    }
    let args: Vec<&str> = match op {
        BranchOp::Switch(_) => vec!["switch", "--no-guess", "--no-recurse-submodules", "--", name],
        BranchOp::Create(_) => vec!["switch", "--no-track", "--no-recurse-submodules", "-c", name],
        BranchOp::Delete(_) => vec!["branch", "-d", "--", name],
        BranchOp::Destroy(_) => vec!["branch", "-D", "--", name],
    };
    Ok(Run { command: view.command(&args), view: Some(view) })
}

/// Whether two branch names can name one file on a file system that folds case and composes
/// accents: equal without regard to case, or, for two names with letters outside ASCII, the ASCII
/// letters of one found in order in the other (an accented letter is one character in one form and
/// an ASCII letter with a mark in the other). The second is wider than the file system's own rule,
/// on purpose: it only sends a rare pair of names to a terminal.
fn same_file_name(a: &str, b: &str) -> bool {
    if a.is_ascii() && b.is_ascii() {
        return a.eq_ignore_ascii_case(b);
    }
    let fold = |s: &str| s.chars().filter(char::is_ascii).collect::<String>().to_ascii_lowercase();
    let within = |short: &str, long: &str| {
        let mut rest = long.chars();
        short.chars().all(|c| rest.any(|l| l == c))
    };
    let (fa, fb) = (fold(a), fold(b));
    a.to_lowercase() == b.to_lowercase() || (!a.is_ascii() && !b.is_ascii() && (within(&fa, &fb) || within(&fb, &fa)))
}

/// Whether a worktree of the repository other than `repo`'s own has `branch` in use: checked out
/// (its HEAD), being rebased (`rebase-merge/head-name`, `rebase-apply/head-name`) or bisected
/// (`BISECT_START`), in the main checkout and in each `worktrees/<name>` of the common git dir.
/// It keeps a person from a mistake; it is no protection against a box, which can write these files.
fn checked_out_elsewhere(repo: &Repo, branch: &str) -> bool {
    let text = |path: PathBuf| read_small(&path, HEAD_LIMIT, false).map(|b| String::from_utf8_lossy(&b).trim().to_string()).unwrap_or_default();
    let names = |git_dir: &Path| {
        let refs = [text(git_dir.join("HEAD")), text(git_dir.join("rebase-merge/head-name")), text(git_dir.join("rebase-apply/head-name"))];
        let mut names: Vec<String> =
            refs.iter().filter_map(|r| r.strip_prefix("ref: ").unwrap_or(r).strip_prefix("refs/heads/")).map(str::to_string).collect();
        names.push(text(git_dir.join("BISECT_START")));
        names
    };
    let holds = |git_dir: &Path| git_dir != repo.git_dir && names(git_dir).iter().any(|n| !n.is_empty() && (n == branch || same_file_name(n, branch)));
    let linked = std::fs::read_dir(repo.common.join("worktrees")).into_iter().flatten().flatten().any(|entry| holds(&entry.path()));
    linked || holds(&repo.common)
}

/// After `git branch -d` worked under a view: removes the branch's reflog from the real repository,
/// which git removed only in the view. Left there, it stops a later branch named under this one
/// (`name/more`) from being created. Only a plain file inside the repository's own `logs` goes.
/// The branch's `branch.<name>.*` settings stay in the repository's config: a later branch of the
/// same name follows the same remote branch.
pub fn forget_reflog(dir: &str, branch: &str) {
    if !branch_name_ok(branch) {
        return;
    }
    let Ok(repo) = locate(Path::new(dir), true) else { return };
    let log = repo.common.join("logs/refs/heads").join(branch);
    let plain = std::fs::symlink_metadata(&log).is_ok_and(|m| m.is_file());
    let inside = log.parent().and_then(|p| std::fs::canonicalize(p).ok()).is_some_and(|p| within(&p, &repo.common));
    if plain && inside {
        let _ = std::fs::remove_file(&log);
    }
}

/// Whether `name` is a branch name the app may put in a refspec or a config key: what
/// `git check-ref-format --branch` takes, held tighter. No option (`-`), space, control character,
/// `..`, `@{`, `//`, a part that starts with `.` or ends with `.lock`, any of `~^:?*[\`, and no
/// character that reorders or hides text (bidi controls, zero-width marks), so the name co:op
/// writes reads as it is.
pub fn branch_name_ok(name: &str) -> bool {
    !name.is_empty()
        && name != "@"
        && !name.starts_with('-')
        && !name.ends_with('.')
        && !name.contains("..")
        && !name.contains("@{")
        && !name.chars().any(|c| c.is_control() || c.is_whitespace() || "~^:?*[\\".contains(c) || hidden(c))
        && name.split('/').all(|part| !part.is_empty() && !part.starts_with('.') && !part.ends_with(".lock"))
}

/// A character that changes how text around it reads without showing itself.
fn hidden(c: char) -> bool {
    matches!(
        c,
        '\u{00AD}' | '\u{034F}' | '\u{061C}' | '\u{200B}'..='\u{200F}' | '\u{202A}'..='\u{202E}' | '\u{2060}'..='\u{2069}' | '\u{FE00}'..='\u{FE0F}' | '\u{FEFF}'
    )
}

/// Whether `name` is a remote's name the app passes to git: ASCII letters, digits and `-_.`, and
/// never first a `-` (an option) or a `.`.
pub fn remote_name_ok(name: &str) -> bool {
    !name.is_empty() && !name.starts_with(['-', '.']) && name.chars().all(|c| c.is_ascii_alphanumeric() || "-_.".contains(c))
}

/// Whether a remote's address reaches a server over a transport in `NETWORK`: `https://`,
/// `http://`, `ssh://`, `git://`, or ssh's `[user@]host:path`. A path, `file://` or a
/// `<helper>::` address is a folder or a program on this Mac.
pub fn network_url(url: &str) -> bool {
    let url = url.trim();
    if url.is_empty() || url.starts_with('-') || url.contains("::") || url.chars().any(|c| c.is_control() || c.is_whitespace()) {
        return false;
    }
    let (user, host, path) = match url.split_once("://") {
        Some((scheme, rest)) => {
            if !matches!(scheme, "https" | "http" | "ssh" | "git") {
                return false;
            }
            let (authority, path) = rest.split_once('/').unwrap_or((rest, ""));
            let (user, host) = authority.rsplit_once('@').map_or((None, authority), |(u, h)| (Some(u), h));
            (user, host, path)
        }
        // Git reads a colon before any slash as ssh's [user@]host:path.
        None => {
            let Some((place, path)) = url.split_once(':').filter(|(place, _)| !place.contains('/')) else { return false };
            let (user, host) = place.split_once('@').map_or((None, place), |(u, h)| (Some(u), h));
            (user, host, path)
        }
    };
    ends_ok(user, host, path)
}

/// Why a branch that follows no remote branch is not published: the repository has no remote.
pub const NO_REMOTE: &str = "This repository has no remote to publish the branch to.";
/// Why not: several remotes, none named origin.
pub const NO_ORIGIN: &str = "This repository has several remotes and none is named origin, so co:op does not choose one.";
/// Why not: the remote is a folder or a program on this Mac.
pub const LOCAL_PUBLISH: &str = "This repository’s remote is not an https, ssh or git address, and co:op publishes only to those.";
/// Why not: a name co:op does not pass to Git.
pub const ODD_NAME: &str = "The branch or remote name has characters co:op does not pass to Git.";

/// The remote a branch that follows none is published to: the repository's only remote, or
/// `origin` among several; or why there is none. `remotes` are (name, push addresses one per
/// line) as the repository lists them; a name is matched exactly, never guessed from an address,
/// and every address a push would reach must be a network one.
pub fn publish_remote<'a>(remotes: &'a [(String, String)], branch: &str) -> Result<&'a str, &'static str> {
    let (name, url) = match remotes {
        [] => return Err(NO_REMOTE),
        [only] => only,
        many => many.iter().find(|(name, _)| name == "origin").ok_or(NO_ORIGIN)?,
    };
    if !remote_name_ok(name) || !branch_name_ok(branch) {
        return Err(ODD_NAME);
    }
    if url.trim().is_empty() || !url.lines().all(network_url) {
        return Err(LOCAL_PUBLISH);
    }
    Ok(name)
}

/// The command that makes `branch` follow `remote`'s branch of the same name, for the person to
/// copy where co:op does not write the config, or ODD_NAME when either name fails its check.
pub fn upstream_command(remote: &str, branch: &str) -> Result<String, &'static str> {
    if !remote_name_ok(remote) || !branch_name_ok(branch) {
        return Err(ODD_NAME);
    }
    Ok(format!("git push -u {remote} refs/heads/{branch}:refs/heads/{branch}"))
}

/// After the app published `branch` to `remote`: makes it follow `remote`'s branch of the same
/// name. Writes exactly `branch.<branch>.remote` and `branch.<branch>.merge` in the repository's
/// own config. Both names are checked again, and the remote must be one that config names.
/// A checkout whose `.git` is its own folder, and a linked worktree, write their common config, the
/// folder `locate` proved through handles. A submodule fails with `ErrorKind::Unsupported` and
/// writes nothing: its config is the superproject's `modules/` entry, which the app leaves to the
/// person. The box can write the git
/// dir, so the config is never written where it lies: the folder `locate` found is opened once
/// (`Dir`), its config read as a plain file, a copy in the app's folder gets both keys from
/// `git config --file`, run outside any repository, and `OpView::put` renames the copy into place
/// in that folder under git's lock, only if the config is still what was read. Both keys land
/// together or not at all.
pub fn set_upstream(dir: &str, branch: &str, remote: &str) -> std::io::Result<()> {
    set_upstream_with(dir, branch, remote, || {}, || {})
}

/// `set_upstream`, with `located` run once the repository is found and `between` once the copy is
/// written, before it is put back.
fn set_upstream_with(dir: &str, branch: &str, remote: &str, located: impl FnOnce(), between: impl FnOnce()) -> std::io::Result<()> {
    if !branch_name_ok(branch) || !remote_name_ok(remote) {
        return Err(other("the branch or remote name is not one co:op writes"));
    }
    let repo = locate(Path::new(dir), true)?;
    // A git dir that is its own common dir but not this checkout's `.git` folder: a submodule.
    if repo.git_dir != repo.work.join(".git") && repo.common == repo.git_dir {
        return Err(std::io::Error::new(std::io::ErrorKind::Unsupported, "a submodule"));
    }
    located();
    // The folder `locate` found, not one a link put in its place since.
    let common = Dir::open_as(&repo.common, repo.common_id)?;
    let was = common.stamp("config");
    let data = common.read("config", CONFIG_LIMIT)?;
    static SEQ: AtomicU64 = AtomicU64::new(0);
    let scratch = root()?.join(format!("upstream-{}-{}", std::process::id(), SEQ.fetch_add(1, Ordering::Relaxed)));
    std::fs::DirBuilder::new().mode(0o700).create(&scratch)?;
    let copy = scratch.join("config");
    let made = (|| -> std::io::Result<Vec<u8>> {
        write_whole(&copy, &data)?;
        // The remote is one this very config names.
        let mut cmd = pinned();
        cmd.current_dir("/").env("GIT_CEILING_DIRECTORIES", "/").args(["config", "--file"]).arg(&copy).arg("--get").arg(format!("remote.{remote}.url"));
        if !output_within(cmd, Duration::from_secs(10))?.status.success() {
            return Err(other(format!("the repository has no remote named {remote}")));
        }
        for (key, value) in [(format!("branch.{branch}.remote"), remote.to_string()), (format!("branch.{branch}.merge"), format!("refs/heads/{branch}"))] {
            let mut cmd = pinned();
            cmd.current_dir("/").env("GIT_CEILING_DIRECTORIES", "/").args(["config", "--file"]).arg(&copy).arg(&key).arg(value);
            if !output_within(cmd, Duration::from_secs(10))?.status.success() {
                return Err(other(format!("Git could not write {key}")));
            }
        }
        read_small(&copy, CONFIG_LIMIT, false)
    })();
    let _ = std::fs::remove_dir_all(&scratch);
    let edited = made?;
    between();
    let unchanged = |d: &Dir| d.stamp("config") == was && d.read("config", CONFIG_LIMIT).is_ok_and(|now| now == data);
    match OpView::put(&common, "config", unchanged, Some(&edited)) {
        true => Ok(()),
        false => Err(other("the repository’s config changed or is locked; nothing was written")),
    }
}

fn op_view(dir: &str) -> std::io::Result<OpView> {
    let repo = locate(Path::new(dir), true)?;
    check_alternates(&repo)?;
    static SEQ: AtomicU64 = AtomicU64::new(0);
    let app = root()?;
    let view_dir = app.join(format!("op-{}-{}", std::process::id(), SEQ.fetch_add(1, Ordering::Relaxed)));
    let _ = std::fs::remove_dir_all(&view_dir);
    let made = (|| -> std::io::Result<OpView> {
        layout(&view_dir, &repo, false)?;
        let dropped = write_configs(&view_dir, &raw_configs(&repo)?, &app)?;
        let head = read_small(&repo.git_dir.join("HEAD"), HEAD_LIMIT, true)?;
        std::fs::write(view_dir.join("HEAD"), &head)?;
        std::fs::write(view_dir.join("person.gitconfig"), person_config(&repo, &app)?)?;
        let shallow = stamp(&repo.common.join("shallow"));
        Ok(OpView { dir: view_dir.clone(), repo, cwd: PathBuf::from(dir), dropped, head, shallow })
    })();
    made.inspect_err(|_| _ = std::fs::remove_dir_all(&view_dir))
}

/// The view a demo pull request holds in place of a real one: it names a folder that cannot
/// exist, as /dev/null is a file, so it runs nothing, and dropping it reads, writes and removes
/// nothing.
fn inert_view() -> OpView {
    let none = PathBuf::from("/dev/null/coop-demo");
    let repo = Repo { work: none.clone(), git_dir: none.clone(), common: none.clone(), git_id: (0, 0), common_id: (0, 0) };
    OpView { dir: none.clone(), repo, cwd: none, dropped: Vec::new(), head: Vec::new(), shallow: None }
}

/// Refuses a repository that borrows objects from another (`objects/info/alternates`, or
/// `http-alternates`) for a fetch, pull or push: a fetch tells the remote the other repository's
/// branch tips, and a push could send its objects. Readers still follow alternates, as forkspace's
/// do.
fn check_alternates(repo: &Repo) -> std::io::Result<()> {
    let objects = repo.common.join("objects");
    let refuse = |what: &str| other(format!("this repository borrows objects from {what}; fetch and push it in a terminal"));
    if std::fs::symlink_metadata(objects.join("info/http-alternates")).is_ok() {
        return Err(refuse("the URLs in objects/info/http-alternates"));
    }
    let list = match read_small(&objects.join("info/alternates"), POINTER_LIMIT, false) {
        Err(e) if e.kind() == std::io::ErrorKind::NotFound => return Ok(()),
        read => read?,
    };
    for line in String::from_utf8_lossy(&list).lines().map(str::trim).filter(|l| !l.is_empty() && !l.starts_with('#')) {
        let inside = !line.starts_with('"') && std::fs::canonicalize(objects.join(line)).is_ok_and(|p| within(&p, &repo.common));
        if !inside {
            return Err(refuse(line));
        }
    }
    Ok(())
}

/// A push of a repository that keeps files in Git LFS. Its LFS objects reach the server through
/// git-lfs's pre-push hook, and no hook runs here, so `git-lfs push` runs first, under the same
/// view and with the person's own credentials, and the push only if it worked.
fn lfs_then_push(view: &OpView, args: &[&str], rest: &[&str]) -> std::io::Result<Command> {
    let lfs = lfs_program().ok_or_else(|| other("this repository keeps files in Git LFS, and git-lfs is not installed"))?;
    let remote = match rest.iter().find(|a| !a.starts_with('-')) {
        Some(remote) => remote.to_string(),
        None => {
            let push = view.command(&["rev-parse", "--abbrev-ref", "--symbolic-full-name", "@{push}"]);
            let push = output_within(push, Duration::from_secs(10))?;
            let push = String::from_utf8_lossy(&push.stdout).trim().to_string();
            push.split_once('/').map(|(remote, _)| remote.to_string()).ok_or_else(|| other("the branch has no remote to push to"))?
        }
    };
    let git = view.command(args);
    let mut sh = Command::new("/bin/sh");
    sh.args(["-c", "lfs=\"$0\"; remote=\"$1\"; shift; \"$lfs\" push \"$remote\" HEAD || exit; exec \"$@\""]);
    sh.arg(lfs).arg(remote).arg(git.get_program()).args(git.get_args());
    for (key, value) in git.get_envs() {
        match value {
            Some(value) => sh.env(key, value),
            None => sh.env_remove(key),
        };
    }
    if let Some(dir) = git.get_current_dir() {
        sh.current_dir(dir);
    }
    Ok(sh)
}

/// `git worktree remove [--force] <path>`, run by `op`. The check that a worktree holds no changes
/// is git's own `git status` in that worktree, with its repository's config, so the check runs
/// here under a view, and git removes with `--force`. git is then given the real git dir: it
/// deletes the folder and edits the worktree list, and runs no hook and passes no file through a
/// filter. A worktree with submodules is refused, as git refuses it. The folder can change between
/// the check and the removal, as between git's own.
fn remove_worktree(dir: &str, args: &[&str]) -> std::io::Result<Run> {
    let force = args.iter().any(|a| matches!(*a, "--force" | "-f"));
    let Some(path) = args.iter().rev().find(|a| !a.starts_with('-')) else { return Err(other("git worktree remove needs a path")) };
    let main = locate(Path::new(dir), true)?;
    let mut clean = false;
    if !force && Path::new(path).exists() {
        let unreadable = || other(format!("could not read the worktree {path}"));
        if read(path, &["ls-files", "--stage"]).ok_or_else(unreadable)?.lines().any(|l| l.starts_with("160000 ")) {
            return Err(other("working trees containing submodules cannot be moved or removed"));
        }
        if !read(path, &["status", "--porcelain", "--ignore-submodules=all"]).ok_or_else(unreadable)?.trim().is_empty() {
            return Err(other(format!("'{path}' contains modified or untracked files, use --force to delete it")));
        }
        clean = true;
    }
    let mut cmd = pinned();
    cmd.current_dir(dir).env("GIT_DIR", &main.git_dir).args(["worktree", "remove"]);
    if force || clean {
        cmd.arg("--force");
    }
    cmd.args(args.iter().filter(|a| !matches!(**a, "--force" | "-f")));
    Ok(Run { command: cmd, view: None })
}

#[cfg(test)]
pub(crate) mod tests;
