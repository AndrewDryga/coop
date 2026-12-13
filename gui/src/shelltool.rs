//! The optional `coop` command for a terminal: a link from a folder on the PATH to the coop this
//! app carries. The link is the only thing written, and only a link this app made is ever
//! replaced or removed.
use std::path::{Path, PathBuf};

#[derive(Debug, PartialEq)]
pub enum Installed {
    /// The link is there now. `on_path` is false when the shell would not find it.
    Linked { at: PathBuf, on_path: bool },
    /// Another coop holds the name. It was left as it is.
    Foreign { at: PathBuf },
    Failed { at: PathBuf, why: String },
}

#[derive(Debug, PartialEq)]
pub enum Removed {
    Unlinked { at: PathBuf },
    /// A coop this app did not link. It was left as it is.
    Foreign { at: PathBuf },
    Absent,
    Failed { at: PathBuf, why: String },
}

/// The folders a link may go in, most widely used first.
pub fn folders(home: &str) -> Vec<PathBuf> {
    let mut out = vec![PathBuf::from("/usr/local/bin")];
    // Without a home folder the second place would be a folder beside wherever the app runs.
    if Path::new(home).is_absolute() {
        out.push(Path::new(home).join(".local/bin"));
    }
    out
}

/// Whether the entry is a link into an app bundle's coop: this app's, or a copy of it that has
/// since moved or been replaced.
fn ours(entry: &Path) -> bool {
    let Ok(target) = std::fs::read_link(entry) else { return false };
    // This app's bundle by its name, or any bundle that holds this app's binary beside its
    // coop: a renamed copy. Another program's bundle with a coop inside is not ours.
    target.ends_with("Contents/MacOS/coop")
        && target.ancestors().nth(3).is_some_and(|app| app.file_name().is_some_and(|n| n == "co-op.app") || target.with_file_name("coop-gui").is_file())
}

fn exists(entry: &Path) -> bool {
    std::fs::symlink_metadata(entry).is_ok()
}

/// Links `coop` in the first folder that can take it to `own`, the app's coop. `path` is the
/// shell's PATH, to say whether the shell finds the link.
pub fn install(own: &Path, folders: &[PathBuf], path: &str) -> Installed {
    let on_path = |dir: &Path| path.split(':').any(|p| Path::new(p) == dir);
    // A coop from somewhere else, in any of the folders, comes first on someone's PATH: adding
    // a second one beside it would leave two versions answering to one name.
    if let Some(at) = folders.iter().map(|d| d.join("coop")).find(|e| exists(e) && !ours(e)) {
        return Installed::Foreign { at };
    }
    let mut last = None;
    for dir in folders {
        let at = dir.join("coop");
        let made = (|| {
            std::fs::create_dir_all(dir)?;
            // A new link under another name, renamed over the old one: the name never points
            // nowhere, and a failure leaves the old link.
            let fresh = dir.join(format!(".coop-link-{}", std::process::id()));
            let _ = std::fs::remove_file(&fresh);
            std::os::unix::fs::symlink(own, &fresh)?;
            std::fs::rename(&fresh, &at).inspect_err(|_| {
                let _ = std::fs::remove_file(&fresh);
            })
        })();
        match made {
            Ok(()) => {
                // One link is enough: an older one of ours in a later folder would go stale.
                for other in folders.iter().filter(|d| *d != dir).map(|d| d.join("coop")) {
                    if ours(&other) {
                        let _ = std::fs::remove_file(other);
                    }
                }
                return Installed::Linked { on_path: on_path(dir), at };
            }
            Err(err) => last = Some(Installed::Failed { at, why: err.to_string() }),
        }
    }
    last.unwrap_or(Installed::Failed { at: PathBuf::from("coop"), why: "there is no folder to put it in".into() })
}

/// Removes the link this app made, from every folder that has one.
pub fn remove(folders: &[PathBuf]) -> Removed {
    let mut out = Removed::Absent;
    for at in folders.iter().map(|d| d.join("coop")).filter(|e| exists(e)) {
        if !ours(&at) {
            if out == Removed::Absent {
                out = Removed::Foreign { at };
            }
            continue;
        }
        match std::fs::remove_file(&at) {
            Ok(()) => out = Removed::Unlinked { at },
            Err(err) => return Removed::Failed { at, why: err.to_string() },
        }
    }
    out
}

/// The PATH a new terminal has, asked of the person's login shell. The app's own PATH is the
/// bare one macOS gives a program opened from the Dock.
pub fn shell_path() -> String {
    let shell = std::env::var("SHELL").ok().filter(|s| Path::new(s).is_file()).unwrap_or_else(|| "/bin/zsh".into());
    // An interactive login shell reads the same files a new terminal window does, and may
    // print a greeting, so the answer is the line after a marker. fish keeps PATH as a list.
    let script = if shell.ends_with("/fish") { "echo; echo coop-path:(string join : $PATH)" } else { "printf '\\ncoop-path:%s\\n' \"$PATH\"" };
    let out = std::process::Command::new(shell).args(["-l", "-i", "-c", script]).stdin(std::process::Stdio::null()).stderr(std::process::Stdio::null()).output();
    out.ok()
        .and_then(|o| String::from_utf8_lossy(&o.stdout).lines().rev().find_map(|l| l.strip_prefix("coop-path:").map(str::to_string)))
        .filter(|p| !p.is_empty())
        .unwrap_or_else(|| "/usr/local/bin:/usr/bin:/bin".into())
}

#[cfg(test)]
mod tests {
    use super::*;

    fn scratch(name: &str) -> PathBuf {
        // A space and a non-ASCII letter: both are ordinary in a Mac's folder names.
        let dir = std::env::temp_dir().join(format!("coop gui é {name} {}", std::process::id()));
        let _ = std::fs::remove_dir_all(&dir);
        std::fs::create_dir_all(&dir).unwrap();
        dir
    }

    fn app(root: &Path, name: &str) -> PathBuf {
        let dir = root.join(name).join("Contents/MacOS");
        std::fs::create_dir_all(&dir).unwrap();
        std::fs::write(dir.join("coop"), "#!/bin/sh\n").unwrap();
        dir.join("coop")
    }

    #[test]
    fn links_once_follows_a_moved_app_and_removes_only_its_own_link() {
        let root = scratch("link");
        let (first, second) = (root.join("no such/bin"), root.join("home/.local/bin"));
        // The first folder cannot be made: its parent is a file.
        std::fs::write(root.join("no such"), "").unwrap();
        let folders = vec![first, second.clone()];
        let own = app(&root, "co-op.app");
        let at = second.join("coop");
        assert_eq!(install(&own, &folders, "/usr/bin"), Installed::Linked { at: at.clone(), on_path: false });
        assert_eq!(std::fs::read_link(&at).unwrap(), own);
        // The app moved: the old link dangles, and installing again points it at the new place.
        let moved = app(&root, "Apps/co-op.app");
        std::fs::remove_dir_all(root.join("co-op.app")).unwrap();
        let path = format!("/usr/bin:{}", second.display());
        assert_eq!(install(&moved, &folders, &path), Installed::Linked { at: at.clone(), on_path: true });
        assert_eq!(std::fs::read_link(&at).unwrap(), moved);
        assert_eq!(remove(&folders), Removed::Unlinked { at: at.clone() });
        assert!(!exists(&at));
        assert_eq!(remove(&folders), Removed::Absent);
        let _ = std::fs::remove_dir_all(root);
    }

    #[test]
    fn another_coop_is_never_replaced_or_removed() {
        let root = scratch("foreign");
        let bin = root.join("bin");
        std::fs::create_dir_all(&bin).unwrap();
        let own = app(&root, "co-op.app");
        let folders = vec![bin.clone(), root.join("later")];
        std::fs::create_dir_all(root.join("Other.app/Contents/MacOS")).unwrap();
        for foreign in ["file", "link", "another app"] {
            let at = bin.join("coop");
            let _ = std::fs::remove_file(&at);
            if foreign == "file" {
                std::fs::write(&at, "another coop\n").unwrap();
            } else if foreign == "link" {
                std::os::unix::fs::symlink(root.join("elsewhere/coop"), &at).unwrap();
            } else {
                std::os::unix::fs::symlink(root.join("Other.app/Contents/MacOS/coop"), &at).unwrap();
            }
            assert_eq!(install(&own, &folders, ""), Installed::Foreign { at: at.clone() }, "{foreign}");
            assert!(!exists(&root.join("later/coop")), "{foreign}: a second coop was added beside the first");
            assert_eq!(remove(&folders), Removed::Foreign { at: at.clone() }, "{foreign}");
            assert!(exists(&at), "{foreign}");
        }
        let _ = std::fs::remove_dir_all(root);
    }
}
