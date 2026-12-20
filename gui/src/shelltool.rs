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

const SYSTEM_LINK: &str = "/usr/local/bin/coop";
const SYSTEM_TARGET: &str = "/Applications/co-op.app/Contents/MacOS/coop";

// The standard Mac login PATH includes /usr/local/bin, usually owned by root.
// Only fixed paths go to the authorization prompt. Never replace an existing file.
fn system_link(install: bool) -> std::io::Result<()> {
    let command = if install {
        "set -e; test ! -L /usr/local; test ! -L /usr/local/bin; /bin/mkdir -p /usr/local/bin; \
         test -x /Applications/co-op.app/Contents/MacOS/coop; test ! -e /usr/local/bin/coop; \
         /bin/ln -s /Applications/co-op.app/Contents/MacOS/coop /usr/local/bin/coop"
    } else {
        // text: a shell script
        "set -e; test ! -L /usr/local; test ! -L /usr/local/bin; \
         test \"$(/usr/bin/readlink /usr/local/bin/coop)\" = /Applications/co-op.app/Contents/MacOS/coop; /bin/unlink /usr/local/bin/coop"
    };
    let out = std::process::Command::new("/usr/bin/osascript")
        .args(["-e", "on run argv", "-e", "do shell script (item 1 of argv) with administrator privileges", "-e", "end run", command])
        .output()?;
    if out.status.success() {
        return Ok(());
    }
    let cancelled = String::from_utf8_lossy(&out.stderr).contains("-128");
    Err(std::io::Error::other(if cancelled { "Cancelled." } else { "macOS could not change the link in /usr/local/bin." }))
}

fn shell_command(path: &str) -> Option<PathBuf> {
    use std::os::unix::fs::PermissionsExt;
    std::env::split_paths(path)
        .filter(|p| p.is_absolute())
        .map(|p| p.join("coop"))
        .find(|p| p.metadata().is_ok_and(|m| m.is_file() && m.permissions().mode() & 0o111 != 0))
}

pub fn install_for_shell(own: &Path, home: &str) -> Installed {
    install_with_probe(own, home, shell_path)
}

fn install_with_probe(own: &Path, home: &str, mut probe: impl FnMut() -> Option<String>) -> Installed {
    let Some(path) = probe() else {
        return Installed::Failed { at: "coop".into(), why: "Could not read your login shell’s PATH.".into() };
    };
    let mut dirs = folders(home);
    dirs.retain(|d| std::env::split_paths(&path).any(|p| p == *d));
    if let Some(at) = shell_command(&path) {
        if std::fs::read_link(&at).as_deref().ok() == Some(own) {
            return Installed::Linked { at, on_path: true };
        }
        if !ours(&at) || !dirs.iter().any(|d| d.join("coop") == at) {
            return Installed::Foreign { at };
        }
    }
    if dirs.is_empty() {
        return Installed::Failed { at: "coop".into(), why: "Your shell searches neither /usr/local/bin nor ~/.local/bin.".into() };
    }
    let result = install(own, &dirs, &path);
    let at = match result {
        Installed::Linked { at, .. } => at,
        Installed::Failed { .. } if dirs.iter().any(|dir| dir.join("coop") == Path::new(SYSTEM_LINK)) => {
            let at = PathBuf::from(SYSTEM_LINK);
            if own != Path::new(SYSTEM_TARGET) {
                return Installed::Failed { at, why: "The app runs from a temporary place. Move it to the Applications folder, open it from there, and try again.".into() };
            }
            if let Err(err) = system_link(true) {
                return Installed::Failed { at, why: err.to_string() };
            }
            at
        }
        other => return other,
    };
    let on_path = probe().as_deref().and_then(shell_command).is_some_and(|cmd| std::fs::read_link(cmd).as_deref().ok() == Some(own));
    Installed::Linked { at, on_path }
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
            if std::fs::read_link(&at).as_deref().ok() == Some(own) {
                return Ok(());
            }
            if !ours(&at) {
                return std::os::unix::fs::symlink(own, &at);
            }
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
        let result = std::fs::remove_file(&at).or_else(|err| {
            if at == Path::new(SYSTEM_LINK) && std::fs::read_link(&at).as_deref().ok() == Some(Path::new(SYSTEM_TARGET)) {
                system_link(false)
            } else {
                Err(err)
            }
        });
        match result {
            Ok(()) => out = Removed::Unlinked { at },
            Err(err) => return Removed::Failed { at, why: err.to_string() },
        }
    }
    out
}

/// The PATH a new terminal has, asked of the person's login shell. The app's own PATH is the
/// bare one macOS gives a program opened from the Dock.
fn shell_path() -> Option<String> {
    let shell = std::env::var("SHELL").ok().filter(|s| Path::new(s).is_file()).unwrap_or_else(|| "/bin/zsh".into());
    // An interactive login shell reads the same files a new terminal window does, and may
    // print a greeting, so the answer is the line after a marker. fish keeps PATH as a list.
    // text: a shell script
    let script = if shell.ends_with("/fish") { "echo; echo coop-path:(string join : $PATH)" } else { "printf '\\ncoop-path:%s\\n' \"$PATH\"" };
    let out = std::process::Command::new(shell).args(["-l", "-i", "-c", script]).stdin(std::process::Stdio::null()).stderr(std::process::Stdio::null()).output();
    out.ok()
        .filter(|o| o.status.success())
        .and_then(|o| String::from_utf8_lossy(&o.stdout).lines().rev().find_map(|l| l.strip_prefix("coop-path:").map(str::to_string)))
        .filter(|p| !p.is_empty())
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
    fn install_uses_the_login_path_and_verifies_the_command_a_new_shell_sees() {
        use std::os::unix::fs::PermissionsExt;
        let root = scratch("path");
        let own = app(&root, "co-op.app");
        std::fs::set_permissions(&own, std::fs::Permissions::from_mode(0o755)).unwrap();
        let home = root.to_str().unwrap();
        let bin = root.join(".local/bin");
        let at = bin.join("coop");
        let other = root.join("other");
        let path = format!("{}:{}", other.display(), bin.display());
        assert!(matches!(install_with_probe(&own, home, || None), Installed::Failed { .. }));
        assert!(matches!(install_with_probe(&own, home, || Some(other.display().to_string())), Installed::Failed { .. }));
        assert!(!exists(&at));
        std::fs::create_dir_all(&other).unwrap();
        let foreign = other.join("coop");
        std::fs::copy(&own, &foreign).unwrap();
        assert_eq!(install_with_probe(&own, home, || Some(path.clone())), Installed::Foreign { at: foreign.clone() });
        assert!(!exists(&at));
        std::fs::remove_file(&foreign).unwrap();
        std::os::unix::fs::symlink(&own, &foreign).unwrap();
        assert_eq!(install_with_probe(&own, home, || Some(path.clone())), Installed::Linked { at: foreign.clone(), on_path: true });
        assert!(!exists(&at));
        std::fs::remove_file(&foreign).unwrap();
        let mut probes = [path.clone(), other.display().to_string()].into_iter();
        assert_eq!(install_with_probe(&own, home, || probes.next()), Installed::Linked { at: at.clone(), on_path: false });
        assert_eq!(install_with_probe(&own, home, || Some(path.clone())), Installed::Linked { at: at.clone(), on_path: true });
        assert_eq!(std::fs::read_link(at).unwrap(), own);
        std::fs::remove_dir_all(root).unwrap();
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
