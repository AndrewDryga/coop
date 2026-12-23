//! What a click on a file link hands to another app. A box writes the files of a project and
//! the text that links to them, so the file's own name, after every symbolic link is followed,
//! decides what opens it: never the name the link shows.

use std::path::{Path, PathBuf};

/// The regular file `path` leads to once every symbolic link on the way is followed, when it is
/// still under one of `roots`. `None` for a folder, a file that is gone, and a path that leads
/// out of every root. What opens is this path and not the link, so a link pointed elsewhere after
/// the check changes nothing.
pub fn resolved(path: &Path, roots: &[String]) -> Option<PathBuf> {
    let real = std::fs::canonicalize(path).ok()?;
    let inside =
        roots.iter().filter(|root| !root.is_empty()).any(|root| std::fs::canonicalize(root).is_ok_and(|root| real.starts_with(root)));
    (inside && std::fs::metadata(&real).is_ok_and(|m| m.is_file())).then_some(real)
}

/// Whether a file's own name says it is a web page.
pub fn is_page(path: &Path) -> bool {
    path.extension().and_then(|e| e.to_str()).is_some_and(|e| e.eq_ignore_ascii_case("html") || e.eq_ignore_ascii_case("htm"))
}

/// The command that shows a page in `browser`, the app that opens `https` addresses. The page
/// goes to that app whatever macOS would choose for the file itself: a file can carry its own
/// choice of app (the Open With attribute), and a box can write attributes. There is no form of
/// this command that lets macOS choose.
pub fn page_command(page: &Path, browser: &str) -> std::process::Command {
    let mut open = std::process::Command::new("/usr/bin/open");
    open.args(["-a", browser])
        .arg(page)
        .stdin(std::process::Stdio::null())
        .stdout(std::process::Stdio::null())
        .stderr(std::process::Stdio::null());
    open
}

/// The app that opens `https` addresses on this Mac, as a path to its bundle: the browser the
/// person chose. `None` when macOS names none.
pub fn browser() -> Option<String> {
    use objc2::msg_send;
    use objc2::rc::Retained;
    use objc2::runtime::{AnyClass, AnyObject};
    use objc2_foundation::NSString;
    let (workspace, url) = (AnyClass::get(c"NSWorkspace")?, AnyClass::get(c"NSURL")?);
    // SAFETY: documented Foundation and AppKit calls with these signatures. Each returns an
    // object or nil, and nil ends the chain here.
    unsafe {
        let shared: Option<Retained<AnyObject>> = msg_send![workspace, sharedWorkspace];
        let address: Option<Retained<AnyObject>> = msg_send![url, URLWithString: &*NSString::from_str("https://example.com/")];
        let app: Option<Retained<AnyObject>> = msg_send![&*shared?, URLForApplicationToOpenURL: &*address?];
        let path: Option<Retained<NSString>> = msg_send![&*app?, path];
        path.map(|path| path.to_string()).filter(|path| path.ends_with(".app"))
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn a_page_link_opens_the_file_it_leads_to_and_only_a_page_goes_to_the_browser() {
        let root = std::env::temp_dir().join(format!("coop-gui-links-{}", std::process::id()));
        let project = root.join("project");
        std::fs::create_dir_all(project.join("out")).unwrap();
        std::fs::write(root.join("outside.html"), "o").unwrap();
        std::fs::write(project.join("out/report.html"), "r").unwrap();
        std::fs::write(project.join("out/PAGE.HTM"), "p").unwrap();
        std::fs::write(project.join("run.command"), "#!/bin/sh\n").unwrap();
        let link = |to: &Path, name: &str| {
            let at = project.join(name);
            std::os::unix::fs::symlink(to, &at).unwrap();
            at
        };
        let roots = [String::new(), project.to_str().unwrap().to_string()];
        let real = |path: &Path| std::fs::canonicalize(path).unwrap();

        // A page is opened by its real path, whatever case its ending is written in.
        let page = resolved(&project.join("out/report.html"), &roots).unwrap();
        assert_eq!(page, real(&project.join("out/report.html")));
        assert!(is_page(&page) && is_page(&resolved(&project.join("out/PAGE.HTM"), &roots).unwrap()));

        // A box names a link `report.html` and points it at a script: what opens is the script's
        // own path, and its name is no page's, so it never reaches the browser's `open`.
        let script = resolved(&link(&project.join("run.command"), "report.html"), &roots).unwrap();
        assert_eq!(script, real(&project.join("run.command")));
        assert!(!is_page(&script));
        // The other way round, a link with another name that leads to a page is a page.
        assert!(is_page(&resolved(&link(&project.join("out/report.html"), "notes.md"), &roots).unwrap()));

        // Nothing opens for a link out of the project, a folder, a link to a folder, or a file that is gone.
        assert_eq!(resolved(&link(&root.join("outside.html"), "away.html"), &roots), None);
        assert_eq!(resolved(&root.join("outside.html"), &roots), None);
        assert_eq!(resolved(&project.join("out"), &roots), None);
        assert_eq!(resolved(&link(&project.join("out"), "folder.html"), &roots), None);
        assert_eq!(resolved(&project.join("gone.html"), &roots), None);
        assert_eq!(resolved(&link(&project.join("gone.html"), "dangling.html"), &roots), None);
        // No root at all opens nothing: an empty root is not the whole disk.
        assert_eq!(resolved(&project.join("out/report.html"), &[String::new()]), None);
        std::fs::remove_dir_all(&root).unwrap();
    }

    #[test]
    fn a_page_goes_to_the_browser_app_and_not_to_the_file_s_own_app() {
        let args = |command: std::process::Command| command.get_args().map(|a| a.to_string_lossy().to_string()).collect::<Vec<_>>();
        let page = Path::new("/p/out/report.html");
        assert_eq!(args(page_command(page, "/Applications/Safari.app")), ["-a", "/Applications/Safari.app", "/p/out/report.html"]);
        assert_eq!(page_command(page, "/Applications/Safari.app").get_program(), "/usr/bin/open");
        // Whatever this Mac answers, it is an app bundle that is there.
        if let Some(app) = browser() {
            assert!(app.ends_with(".app") && Path::new(&app).is_dir(), "{app}");
        }
    }
}
