//! Keep the reviewed bytes and a binary patch for just the selected staged changes.
//! The index lock belongs to the real checkout. Never roll back another file's staging.
use super::*;
use rustix::fs::{AtFlags, linkat};
use serde::{Deserialize, Serialize};
use std::path::PathBuf;
use std::time::{SystemTime, UNIX_EPOCH};

const WEEK: u64 = 7 * 86400;

#[derive(Clone)]
pub struct Undo {
    pub(super) folder: PathBuf,
    pub count: usize,
}

#[derive(Serialize, Deserialize)]
pub(super) struct Receipt {
    project: PathBuf,
    branch: String,
    head: String,
    at: u64,
    patch: [u8; 32],
    #[serde(default)]
    partial: HashMap<String, String>,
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

pub fn latest(dir: &str) -> Option<Undo> {
    let project = fs::canonicalize(dir).ok()?;
    let now = SystemTime::now().duration_since(UNIX_EPOCH).ok()?.as_secs();
    fs::read_dir(super::super::root().ok()?)
        .ok()?
        .flatten()
        .filter_map(|entry| {
            if !entry.file_name().to_str()?.starts_with("undo-") || !entry.file_type().ok()?.is_dir() {
                return None;
            }
            let folder = entry.path();
            let info = receipt(&folder).ok()?;
            if now.saturating_sub(info.at) > WEEK {
                // Ignore interrupted operations. Their only remaining copy may be here.
                if !folder.join("restoring").exists() {
                    let _ = fs::remove_dir_all(folder);
                }
                return None;
            }
            (info.project == project && !folder.join("restoring").exists()).then_some((info.at, folder, info.files.len()))
        })
        .max()
        .map(|(_, folder, count)| Undo { folder, count })
}

pub(super) fn prepare(view: &OpView, folder: &Path, before: &Snapshot, plan: &Plan, lock: &Path) -> Result<Receipt> {
    let selected = &plan.files;
    let path = folder.join("staged.patch");
    let patch = File::create(&path)?;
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
    patch.sync_all()?;
    let mut info = Receipt {
        project: view.repo.work.clone(),
        branch: before.branch.clone(),
        head: before.head.clone(),
        at: SystemTime::now().duration_since(UNIX_EPOCH)?.as_secs(),
        patch: digest(&path)?,
        partial: HashMap::new(),
        files: selected.iter().map(|f| ((**f).clone(), [0; 32])).collect(),
    };
    // Capture the expected post-discard bytes in a private worktree before touching
    // any file. A save racing with discard must never become the baseline for Undo.
    let expected = folder.join("expected");
    fs::create_dir(&expected)?;
    let private_index = folder.join("expected-index");
    let tracked: Vec<_> =
        selected.iter().filter(|f| !plan.partial.contains_key(&f.path) && !matches!(f.status.as_str(), "??" | "A " | "AM")).collect();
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
        if !matches!(file.status.as_str(), "??" | "A " | "AM") {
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
    Ok(())
}

pub fn restore(dir: &str, undo: &Undo) -> Result<()> {
    ensure_idle(dir)?;
    restore_selection(dir, undo)
}

pub(in crate::git) fn restore_selection(dir: &str, undo: &Undo) -> Result<()> {
    let view = op_view(dir)?;
    let git = &view.repo.git_dir;
    ensure_no_operation(git)?;
    let folder = &undo.folder;
    let info = receipt(folder)?;
    ensure!(info.project == view.repo.work && latest(dir).is_some_and(|u| u.folder == *folder), "{STALE}");
    let lock = git.join("index.lock");
    let mut locked = fs::OpenOptions::new().write(true).create_new(true).mode(0o600).open(&lock).context("The Git index is busy.")?;
    let mut published = false;
    let result = (|| -> Result<()> {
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
        let saved = File::open(folder.join("files"))?;
        for (file, after) in &info.files {
            ensure!(safe_path(&file.path) && file.selectable(), "{STALE}");
            if let Some(expected) = info.partial.get(&file.path) {
                ensure!(hunks::entry(&view, &lock, &file.path)? == *expected, "{STALE}");
                // The saved staged patch is relative to HEAD. Reset only
                // this entry in the lock copy before replaying that patch.
                let mut cmd = local(&view, &["restore", "--staged", "--source", &info.head, "--", &file.path]);
                cmd.env("GIT_INDEX_FILE", &lock);
                output(cmd)?;
            } else {
                ensure!(!changed.contains(&file.path), "{STALE}");
            }
            unchanged(&root, file, after)?;
            ensure!(fingerprint(&saved, &file.path, &file.status).ok() == file.fingerprint, "{STALE}");
            if *after != [0; 32] {
                parent(&root, &file.path)?;
            }
        }
        let patch = folder.join("staged.patch");
        ensure!(digest(&patch)? == info.patch, "The saved patch changed.");
        if patch.metadata()?.len() > 0 {
            let mut cmd = local(&view, &["apply", "--cached", "--binary", "--whitespace=nowarn"]);
            cmd.env("GIT_INDEX_FILE", &lock).arg(&patch);
            output(cmd)?;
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
    result.with_context(|| format!("Undo stopped. Saved files are in {}", folder.display()))
}
