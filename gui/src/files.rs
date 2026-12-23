//! File writes shared by the task form, conversation composers and project brief.
use std::fs::{self, File};
use std::io::{self, Read, Write};
use std::path::{Component, Path, PathBuf};

/// Messages carry a path relative to the checkout. Check again at send time:
/// a task may have moved or a local link may now point outside the checkout. A path that ends
/// in a slash names a folder, and must be one.
pub fn available(root: &str, file: &Path) -> bool {
    let folder = file.as_os_str().as_encoded_bytes().ends_with(b"/");
    !root.is_empty()
        && file.starts_with(root)
        && if folder { file.is_dir() } else { file.is_file() }
        && file.canonicalize().ok().zip(Path::new(root).canonicalize().ok()).is_some_and(|(file, root)| file.starts_with(root))
}

/// Where a file in a task's folder is now, when the task moved to another state after the file
/// was named: the task's folder moves with it.
pub fn moved_task_file(path: &Path) -> Option<PathBuf> {
    const TASKS: &str = "/.agent/tasks/";
    let text = path.to_str().filter(|t| !t.split('/').any(|p| p == ".."))?;
    let at = text.find(TASKS)? + TASKS.len();
    let (head, rest) = text.split_at(at);
    let (_, inside) = rest.split_once('/')?;
    let states = ["00_todo", "10_in_progress", "50_blocked", "99_done"];
    states.iter().map(|state| PathBuf::from(format!("{head}{state}/{inside}"))).find(|p| p.is_file())
}

/// Only descend into real directories below the selected checkout. In particular, a
/// project-supplied link in the working state must never redirect a write.
pub fn folder(root: &str, path: &Path) -> io::Result<PathBuf> {
    let mut at = PathBuf::from(root);
    let invalid = || io::Error::other("expected a folder inside the selected project");
    let relative = path.strip_prefix(&at).map_err(|_| invalid())?;
    if !at.symlink_metadata()?.is_dir() {
        return Err(invalid());
    }
    for part in relative.components() {
        let Component::Normal(name) = part else {
            return Err(invalid());
        };
        at.push(name);
        match fs::create_dir(&at) {
            Err(e) if e.kind() != io::ErrorKind::AlreadyExists => return Err(e),
            _ => {}
        }
        if !at.symlink_metadata()?.is_dir() {
            return Err(invalid());
        }
    }
    Ok(at)
}

/// Reserve before copying. Files from different folders often have the same basename.
pub fn attach(dir: &Path, name: &str, mut source: impl Read) -> io::Result<PathBuf> {
    let file = Path::new(name);
    if file.file_name().and_then(|n| n.to_str()) != Some(name) {
        return Err(io::Error::other("invalid attachment name"));
    }
    let stem = file.file_stem().unwrap_or_default().to_string_lossy();
    let ext = file.extension().map(|s| format!(".{}", s.to_string_lossy())).unwrap_or_default();
    for n in 1..=10000 {
        let path = if n == 1 { dir.join(file) } else { dir.join(format!("{stem}-{n}{ext}")) };
        let mut out = match File::create_new(&path) {
            Err(e) if e.kind() == io::ErrorKind::AlreadyExists => continue,
            result => result?,
        };
        if let Err(e) = io::copy(&mut source, &mut out) {
            let _ = fs::remove_file(&path);
            return Err(e);
        }
        return Ok(path);
    }
    Err(io::Error::other("too many attachments with this name"))
}

pub fn copy(dir: &Path, source: &Path) -> io::Result<PathBuf> {
    let name = source.file_name().unwrap_or_default().to_string_lossy();
    attach(dir, &name, File::open(source)?)
}

/// Do not truncate a previous snapshot or follow an existing link on a failed update.
pub fn replace(path: &Path, text: &str) -> io::Result<()> {
    replace_dated(path, text, None)
}

/// `replace`, with the new file dated `modified` when that is given.
pub fn replace_dated(path: &Path, text: &str, modified: Option<std::time::SystemTime>) -> io::Result<()> {
    replace_kept(path, text, modified).map(drop)
}

/// `replace_dated`, returning the new file's metadata read from the handle it was written
/// through: the file this call made, whatever has been put at `path` since.
pub fn replace_kept(path: &Path, text: &str, modified: Option<std::time::SystemTime>) -> io::Result<fs::Metadata> {
    use std::sync::atomic::{AtomicU64, Ordering};
    static SERIAL: AtomicU64 = AtomicU64::new(0);
    let tmp = path.with_file_name(format!(".coop-gui-{}-{}", std::process::id(), SERIAL.fetch_add(1, Ordering::Relaxed)));
    let mut file = File::create_new(&tmp)?;
    let result = file
        .write_all(text.as_bytes())
        .and_then(|_| modified.map_or(Ok(()), |at| file.set_modified(at)))
        .and_then(|_| fs::rename(&tmp, path));
    if result.is_err() {
        let _ = fs::remove_file(tmp);
    }
    result.and_then(|_| file.metadata())
}

pub fn attach_task_files(root: &str, path: Option<&str>, files: &[PathBuf]) -> io::Result<()> {
    let path = Path::new(path.ok_or_else(|| io::Error::other("missing task folder"))?);
    let parent = path.parent().filter(|_| path.ends_with("task.md")).unwrap_or(path);
    let task = folder(root, parent)?;
    let file = task.join("task.md");
    if !file.symlink_metadata()?.is_file() {
        return Err(io::Error::other("invalid task file"));
    }
    let mut listed = Vec::new();
    let copied = files.iter().try_for_each(|f| {
        let sub = if crate::model::is_image(&f.to_string_lossy()) { "screenshots" } else { "artifacts" };
        let dir = folder(root, &task.join(sub))?;
        let saved = copy(&dir, f)?;
        listed.push(format!("{sub}/{}", saved.file_name().unwrap_or_default().to_string_lossy()));
        Ok(())
    });
    if !listed.is_empty() {
        let text = fs::read_to_string(&file)?;
        replace(&file, &crate::model::with_attachments(&text, &listed))?;
    }
    copied
}

#[test]
fn copies_are_distinct_and_project_links_cannot_redirect_writes() {
    let root = std::env::temp_dir().join(format!("coop-gui-files-{}", std::process::id()));
    fs::create_dir(&root).unwrap();
    let dir = folder(root.to_str().unwrap(), &root.join("files")).unwrap();
    let first = attach(&dir, "shot.png", &b"one"[..]).unwrap();
    let second = attach(&dir, "shot.png", &b"two"[..]).unwrap();
    assert!(available(root.to_str().unwrap(), &first));
    assert!(!available(root.to_str().unwrap(), &dir.join("missing")));
    assert_eq!(fs::read(&first).unwrap(), b"one");
    assert_eq!(fs::read(&second).unwrap(), b"two");
    assert!(attach(&dir, "../escape", io::empty()).is_err());
    #[cfg(unix)]
    {
        let escape = dir.join("outside");
        std::os::unix::fs::symlink(std::env::current_exe().unwrap(), &escape).unwrap();
        assert!(!available(root.to_str().unwrap(), &escape));
        std::os::unix::fs::symlink(&dir, root.join(".agent")).unwrap();
        assert!(folder(root.to_str().unwrap(), &root.join(".agent/tmp")).is_err());
        std::os::unix::fs::symlink(&first, dir.join("status")).unwrap();
        replace(&dir.join("status"), "current").unwrap();
        assert_eq!(fs::read(first).unwrap(), b"one");
    }
    fs::remove_dir_all(root).unwrap();
}

#[test]
fn a_task_file_is_found_after_its_task_moved() {
    let root = std::env::temp_dir().join(format!("coop-gui-moved-{}", std::process::id()));
    let now = root.join(".agent/tasks/10_in_progress/fix-login");
    fs::create_dir_all(&now).unwrap();
    fs::write(now.join("shot.png"), b"png").unwrap();
    let named = root.join(".agent/tasks/00_todo/fix-login/shot.png");
    assert_eq!(moved_task_file(&named), Some(now.join("shot.png")));
    assert_eq!(moved_task_file(&root.join(".agent/tasks/00_todo/fix-login/gone.png")), None);
    assert_eq!(moved_task_file(&root.join(".agent/tasks/00_todo/../10_in_progress/fix-login/shot.png")), None);
    assert_eq!(moved_task_file(&root.join("elsewhere/shot.png")), None);
    fs::remove_dir_all(root).unwrap();
}

// A folder named in a message: a path that ends in a slash is a folder inside the checkout, in
// either checkout only its own, and neither a file, a folder that is gone, nor a link that leads out.
#[test]
fn a_folder_reference_is_a_real_folder_inside_its_checkout() {
    let root = std::env::temp_dir().join(format!("coop-gui-folder-ref-{}", std::process::id()));
    fs::create_dir_all(root.join("one/src/views")).unwrap();
    fs::create_dir_all(root.join("two")).unwrap();
    fs::write(root.join("one/src/file"), "x").unwrap();
    let one = root.join("one").to_str().unwrap().to_string();
    let two = root.join("two").to_str().unwrap().to_string();
    let at = |inside: &str| PathBuf::from(format!("{one}/{inside}"));
    assert!(available(&one, &at("src/views/")));
    assert!(!available(&one, &at("src/file/")));
    assert!(!available(&one, &at("src/views")));
    // Another checkout does not own it.
    assert!(!available(&two, &at("src/views/")));
    #[cfg(unix)]
    {
        std::os::unix::fs::symlink(&two, root.join("one/out")).unwrap();
        assert!(!available(&one, &at("out/")));
    }
    fs::remove_dir_all(root.join("one/src/views")).unwrap();
    assert!(!available(&one, &at("src/views/")));
    fs::remove_dir_all(root).unwrap();
}
