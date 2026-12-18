//! Keep the original file and staged patch for a whole-file discard, or
//! the reverse edit for a hunk. A receipt binds both to the post-discard state.
//! The index lock belongs to the real checkout. Never roll back another file's staging.
use super::*;
use rustix::fs::{AtFlags, linkat};
use serde::{Deserialize, Serialize};
use std::path::PathBuf;
use std::sync::Arc;
use std::time::{SystemTime, UNIX_EPOCH};

mod preview;

const WEEK: u64 = 7 * 86400;

#[derive(Clone, PartialEq)]
pub struct Undo {
    pub(super) folder: PathBuf,
    info: Arc<Receipt>,
    pub blocked: Option<String>,
}

impl Undo {
    pub fn backup(&self) -> &Path {
        &self.folder
    }

    pub fn paths(&self) -> impl ExactSizeIterator<Item = &str> {
        self.info.files.iter().map(|(file, _)| file.path.as_str())
    }

    pub fn time(&self) -> SystemTime {
        UNIX_EPOCH.checked_add(std::time::Duration::from_secs(self.info.at)).unwrap_or(UNIX_EPOCH)
    }

    pub fn hunk(&self) -> Option<usize> {
        (!self.info.partial.is_empty()).then_some(self.info.hunk_line.unwrap_or(0))
    }
}

#[derive(PartialEq, Serialize, Deserialize)]
pub(super) struct Receipt {
    project: PathBuf,
    branch: String,
    head: String,
    at: u64,
    patch: [u8; 32],
    #[serde(default)]
    partial: HashMap<String, String>,
    #[serde(default)]
    hunk_line: Option<usize>,
    pub(super) files: Vec<(Change, [u8; 32])>,
}

fn digest(path: &Path) -> Result<[u8; 32]> {
    let mut hash = Sha256::new();
    let mut file = File::open(path)?;
    let mut block = [0u8; 65536];
    loop {
        let read = file.read(&mut block)?;
        if read == 0 {
            break;
        }
        hash.update(&block[..read]);
    }
    Ok(hash.finalize().into())
}

fn receipt(folder: &Path) -> Result<Receipt> {
    Ok(serde_json::from_slice(&fs::read(folder.join("complete.json"))?)?)
}

// Read receipts once per watch. Reopening history and completing a write
// both start a new watch. Only assess the newest item until history is open.
pub fn history(dir: &str, all: bool) -> Vec<Undo> {
    let Ok(project) = fs::canonicalize(dir) else { return Vec::new() };
    let Ok(entries) = super::super::root().and_then(fs::read_dir) else { return Vec::new() };
    let mut items = Vec::new();
    for entry in entries.flatten() {
        if !entry.file_name().to_string_lossy().starts_with("undo-") || !entry.file_type().is_ok_and(|t| t.is_dir()) {
            continue;
        }
        let folder = entry.path();
        let Ok(info) = receipt(&folder) else { continue };
        if expired(info.at) {
            // Interrupted operations can hold the only remaining copy.
            if !folder.join("restoring").exists() {
                let _ = fs::remove_dir_all(folder);
            }
        } else if info.project == project && !info.files.is_empty() {
            items.push(Undo { folder, info: Arc::new(info), blocked: None });
        }
    }
    items.sort_unstable_by(|a, b| (b.info.at, &b.folder).cmp(&(a.info.at, &a.folder)));
    if !all {
        items.truncate(1);
    }
    items
}

fn expired(at: u64) -> bool {
    SystemTime::now().duration_since(UNIX_EPOCH).unwrap_or_default().as_secs().saturating_sub(at) > WEEK
}

#[cfg(test)]
pub(in crate::git) fn latest(dir: &str) -> Option<Undo> {
    history(dir, false).pop()
}

// A long chain of edits to one file needs one fingerprint and one index
// lookup, regardless of how many times the user discarded a hunk.
pub fn assess(dir: &str, snapshot: &Snapshot, items: &mut [Undo]) {
    if items.is_empty() {
        return;
    }
    let files: HashMap<_, _> = snapshot.files.iter().map(|f| (f.path.as_str(), f.fingerprint)).collect();
    let mut hashes = HashMap::new();
    let root = File::open(dir).ok();
    let mut index = HashMap::new();
    let paths: HashSet<_> = items.iter().flat_map(|u| u.info.partial.keys()).filter(|p| safe_path(p)).collect();
    for group in paths.into_iter().collect::<Vec<_>>().chunks(24) {
        let Ok(mut cmd) = reader(dir, &["ls-files", "--stage", "-z", "--"]) else { continue };
        cmd.env("GIT_LITERAL_PATHSPECS", "1").args(group);
        let Ok(bytes) = output(cmd) else { continue };
        for row in bytes.split(|b| *b == 0) {
            if let Ok(row) = std::str::from_utf8(row)
                && let Some((entry, path)) = row.split_once('\t')
            {
                index.insert(path.to_owned(), entry.to_owned());
            }
        }
    }
    let mut recoverable = HashSet::new();
    for item in items {
        let info = &item.info;
        item.blocked = if expired(info.at) {
            Some("Older than 7 days".into())
        } else if item.folder.join("restoring").exists() {
            Some("Restore interrupted".into())
        } else if info.branch != snapshot.branch {
            Some(format!("Switch to {}", info.branch.trim_start_matches("refs/heads/")))
        } else if info.head != snapshot.head {
            Some("Commit changed".into())
        } else if !item.folder.join(if info.hunk_line.is_some() { "hunk.json" } else { "staged.patch" }).is_file()
            || (info.hunk_line.is_none() && !item.folder.join("files").is_dir())
        {
            Some("Missing backup".into())
        } else {
            info.files.iter().find_map(|(f, after)| {
                let path = f.path.as_str();
                if !safe_path(path) || !f.selectable() {
                    return Some("Cannot restore this file".into());
                }
                let current = hashes.entry((path.to_owned(), *after == [0; 32])).or_insert_with(|| {
                    files
                        .get(path)
                        .copied()
                        .unwrap_or_else(|| fingerprint(root.as_ref()?, path, if *after == [0; 32] { " D" } else { " M" }).ok())
                });
                let reason = if recoverable.contains(&(path, *after)) {
                    "Restore the newer discard first"
                } else if *current != Some(*after) {
                    if *after == [0; 32] { "File exists" } else { "File changed" }
                } else if info.partial.get(path).is_some_and(|expected| index.get(path) != Some(expected))
                    || (!info.partial.contains_key(path) && files.contains_key(path))
                {
                    "Staging changed"
                } else {
                    return None;
                };
                Some(if info.files.len() == 1 { reason.to_owned() } else { format!("{reason} · {path}") })
            })
        };
        if item.blocked.is_none() {
            for (file, _) in &info.files {
                if let Some(before) = file.fingerprint {
                    recoverable.insert((file.path.as_str(), before));
                }
            }
        }
    }
}

pub(super) fn prepare(view: &OpView, folder: &Path, before: &Snapshot, plan: &Plan, lock: &Path) -> Result<Receipt> {
    let selected = &plan.files;
    let hunk = match selected.as_slice() {
        [file] => plan.partial.get(&file.path).and_then(|image| image.undo.as_ref()),
        _ => None,
    };
    let path = folder.join(if hunk.is_some() { "hunk.json" } else { "staged.patch" });
    let patch = File::create(&path)?;
    if let Some(hunk) = hunk {
        serde_json::to_writer(&patch, hunk)?;
    } else {
        for group in selected.chunks(24) {
            let mut cmd = local(
                view,
                &[
                    "diff",
                    "--cached",
                    "--no-color",
                    "--src-prefix=a/",
                    "--dst-prefix=b/",
                    "--binary",
                    "--full-index",
                    "--no-ext-diff",
                    "--no-textconv",
                    "--no-renames",
                    &before.head,
                    "--",
                ],
            );
            cmd.args(group.iter().map(|f| &f.path)).stdout(patch.try_clone()?).stdin(Stdio::null());
            ensure!(cmd.status()?.success(), "Could not save the selected staged changes.");
        }
    }
    patch.sync_all()?;
    let mut info = Receipt {
        project: view.repo.work.clone(),
        branch: before.branch.clone(),
        head: before.head.clone(),
        at: SystemTime::now().duration_since(UNIX_EPOCH)?.as_secs(),
        patch: digest(&path)?,
        partial: HashMap::new(),
        hunk_line: hunk.map(|h| h.line),
        files: selected.iter().map(|f| ((**f).clone(), [0; 32])).collect(),
    };
    // Capture the expected post-discard bytes in a private worktree before touching
    // any file. A save racing with discard must never become the baseline for Undo.
    let expected = folder.join("expected");
    fs::create_dir(&expected)?;
    let private_index = folder.join("expected-index");
    let tracked: Vec<_> = selected.iter().filter(|f| !plan.partial.contains_key(&f.path) && !f.is_new()).collect();
    if !tracked.is_empty() {
        let mut read = local(view, &["read-tree", &before.head]);
        read.env("GIT_INDEX_FILE", &private_index);
        output(read)?;
    }
    for group in tracked.chunks(24) {
        let mut cmd = local(view, &["restore", "--worktree", "--source", &before.head, "--"]);
        cmd.env("GIT_INDEX_FILE", &private_index)
            .env("GIT_WORK_TREE", &expected)
            .current_dir(&expected)
            .args(group.iter().map(|f| &f.path));
        output(cmd)?;
    }
    for (path, image) in &plan.partial {
        use std::os::unix::fs::PermissionsExt;
        let out = expected.join(path);
        fs::create_dir_all(out.parent().context(STALE)?)?;
        fs::write(&out, &image.target)?;
        fs::set_permissions(&out, fs::Permissions::from_mode(image.mode & 0o777))?;
        info.partial.insert(path.clone(), hunks::entry(view, lock, path)?);
    }
    let expected_root = File::open(&expected)?;
    for (file, after) in &mut info.files {
        if !file.is_new() {
            *after = fingerprint(&expected_root, &file.path, " M")?;
        }
    }
    if !tracked.is_empty() {
        fs::remove_file(private_index)?;
    }
    fs::write(folder.join("pending.json"), serde_json::to_vec(&info)?)?;
    Ok(info)
}

fn install(from: &File, root: &File, path: &str) -> Result<()> {
    use rustix::fs::mkdirat;
    let (source, name) = parent(from, path)?;
    let mut dest = root.try_clone()?;
    for part in path.split('/').take(path.matches('/').count()) {
        match mkdirat(&dest, part, Mode::from_raw_mode(0o755)) {
            Ok(()) | Err(rustix::io::Errno::EXIST) => (),
            Err(e) => return Err(e.into()),
        }
        dest = openat(&dest, part, OFlags::RDONLY | OFlags::DIRECTORY | OFlags::NOFOLLOW | OFlags::CLOEXEC, Mode::empty())?.into();
    }
    linkat(&source, name, &dest, name, AtFlags::empty())?;
    Ok(())
}

pub(super) fn publish(info: &Receipt, folder: &Path, root: &File) -> Result<()> {
    let expected = File::open(folder.join("expected"))?;
    for (file, after) in &info.files {
        if *after != [0; 32] {
            install(&expected, root, &file.path)?;
        }
        unchanged(root, file, after)?;
    }
    fs::remove_dir_all(folder.join("expected"))?;
    Ok(())
}

fn unchanged(root: &File, file: &Change, after: &[u8; 32]) -> Result<()> {
    let status = if *after == [0; 32] { " D" } else { " M" };
    ensure!(fingerprint(root, &file.path, status).as_ref().ok() == Some(after), "{STALE}");
    Ok(())
}

pub(super) fn finish(info: &Receipt, folder: &Path, root: &File) -> Result<()> {
    for (file, after) in &info.files {
        unchanged(root, file, after)?;
    }
    fs::rename(folder.join("pending.json"), folder.join("complete.json"))?;
    // Keep displaced originals through publication, including interrupted
    // writes. A completed hunk can now be restored from its reverse edit.
    if info.hunk_line.is_some() {
        let _ = fs::remove_dir_all(folder.join("files"));
    }
    Ok(())
}

pub fn restore(dir: &str, undo: &Undo) -> Result<()> {
    ensure_idle(dir)?;
    restore_selection(dir, undo)
}

fn read_hunk(folder: &Path, info: &Receipt) -> Result<hunks::Reverse> {
    let bytes = fs::read(folder.join("hunk.json"))?;
    ensure!(<[u8; 32]>::from(Sha256::digest(&bytes)) == info.patch, "The saved hunk changed.");
    Ok(serde_json::from_slice(&bytes)?)
}

// Rebuild in the disposable Git view. A failed check leaves the receipt
// reusable. The same fingerprint and no-overwrite checks apply to both formats.
fn expand_hunk(dir: &str, view: &OpView, lock: &Path, root: &File, folder: &Path, info: &Receipt) -> Result<File> {
    use std::os::unix::fs::PermissionsExt;
    let [(file, after)] = info.files.as_slice() else { bail!("{STALE}") };
    let path = &file.path;
    ensure!(safe_path(path) && file.selectable(), "{STALE}");
    let expected = info.partial.get(path).context(STALE)?;
    ensure!(hunks::entry(view, lock, path)? == *expected, "Staging changed for {path}.");
    unchanged(root, file, after)?;
    let hunk = read_hunk(folder, info)?;
    let (current, mode) = contents(root, path)?;
    let saved = view.dir.join("restored");
    let out = saved.join(path);
    fs::create_dir_all(out.parent().context(STALE)?)?;
    fs::write(&out, hunk.work.restore(String::from_utf8(current)?)?)?;
    fs::set_permissions(&out, fs::Permissions::from_mode(mode & 0o777))?;
    if let Some(index) = hunk.index {
        // Read the exact blob verified in the locked copy of the index.
        let current = hunks::blob(dir, expected.split_whitespace().nth(1).context(STALE)?)?;
        hunks::put(view, lock, path, &index.restore(current)?)?;
    }
    Ok(File::open(saved)?)
}

pub(in crate::git) fn restore_selection(dir: &str, undo: &Undo) -> Result<()> {
    let view = op_view(dir)?;
    let git = &view.repo.git_dir;
    ensure_no_operation(git)?;
    let folder = &undo.folder;
    let lock = git.join("index.lock");
    let mut locked = fs::OpenOptions::new().write(true).create_new(true).mode(0o600).open(&lock).context("The Git index is busy. Try again.")?;
    let mut published = false;
    let result = (|| -> Result<()> {
        let info = receipt(folder).context("This discard is no longer available.")?;
        ensure!(
            info == *undo.info && info.project == view.repo.work && !expired(info.at) && !folder.join("restoring").exists(),
            "This discard is no longer available."
        );
        let mut index = fs::OpenOptions::new().read(true).custom_flags(libc::O_NOFOLLOW | libc::O_NONBLOCK).open(git.join("index"))?;
        ensure!(index.metadata()?.is_file(), "{STALE}");
        std::io::copy(&mut index, &mut locked)?;
        drop(locked);
        let still_here = || -> Result<()> {
            ensure!(
                fs::read(git.join("HEAD"))? == view.head
                    && fs::canonicalize(dir)? == info.project
                    && output(local(&view, &["rev-parse", "HEAD"]))? == format!("{}\n", info.head).as_bytes(),
                "{STALE}"
            );
            Ok(())
        };
        // The receipt verifies every restored path below.
        let fresh = inspect_paths(dir, Some(&HashSet::new()))?;
        ensure!(fresh.branch == info.branch && fresh.head == info.head, "{STALE}");
        let changed: HashSet<_> = fresh.files.iter().map(|f| &f.path).collect();
        let root = File::open(dir)?;
        let compact = info.hunk_line.is_some();
        let saved = if compact { expand_hunk(dir, &view, &lock, &root, folder, &info)? } else { File::open(folder.join("files"))? };
        for (file, after) in &info.files {
            ensure!(safe_path(&file.path) && file.selectable(), "{STALE}");
            if !compact && let Some(expected) = info.partial.get(&file.path) {
                ensure!(hunks::entry(&view, &lock, &file.path)? == *expected, "{STALE}");
                // The saved staged patch is relative to HEAD. Reset only
                // this entry in the lock copy before replaying that patch.
                let mut cmd = local(&view, &["restore", "--staged", "--source", &info.head, "--", &file.path]);
                cmd.env("GIT_INDEX_FILE", &lock);
                output(cmd)?;
            } else if !compact {
                ensure!(!changed.contains(&file.path), "{STALE}");
            }
            unchanged(&root, file, after)?;
            ensure!(fingerprint(&saved, &file.path, &file.status).ok() == file.fingerprint, "{STALE}");
            if *after != [0; 32] {
                parent(&root, &file.path)?;
            }
        }
        if !compact {
            let patch = folder.join("staged.patch");
            ensure!(digest(&patch)? == info.patch, "The saved patch changed.");
            if patch.metadata()?.len() > 0 {
                let mut cmd = local(&view, &["apply", "--cached", "--binary", "--whitespace=nowarn"]);
                cmd.env("GIT_INDEX_FILE", &lock).arg(&patch);
                output(cmd)?;
            }
        }
        still_here()?;
        let displaced = folder.join("restoring");
        fs::create_dir(&displaced)?;
        let moved = File::open(&displaced)?;
        for (i, (file, after)) in info.files.iter().enumerate() {
            if *after != [0; 32] {
                let (target, name) = parent(&root, &file.path)?;
                let slot = i.to_string();
                renameat(&target, name, &moved, slot.as_str())?;
                ensure!(fingerprint(&moved, &slot, " M")? == *after, "{STALE}");
            }
            if file.fingerprint != Some([0; 32]) {
                // linkat fails if another writer has already created the destination.
                install(&saved, &root, &file.path)?;
            }
            ensure!(fingerprint(&root, &file.path, &file.status).ok() == file.fingerprint, "{STALE}");
        }
        still_here()?;
        fs::rename(&lock, git.join("index"))?;
        published = true;
        let _ = fs::remove_dir_all(folder);
        Ok(())
    })();
    if !published {
        let _ = fs::remove_file(lock);
    }
    if folder.join("restoring").exists() {
        result.with_context(|| format!("Restore interrupted. Recovery files are in {}", folder.display()))
    } else {
        result
    }
}
