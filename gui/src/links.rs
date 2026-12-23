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

/// A tile can outlive a task move or a regenerated report. Only open the
/// regular file the tile described, still in its original checkout. Like
/// read_files, skip links. Keep filesystem checks off the render path.
pub fn artifact(root: &str, shown: &crate::model::Artifact) -> Option<String> {
    let path = Path::new(&shown.path);
    if root.is_empty() {
        return None;
    }
    let checkout = std::fs::canonicalize(root).ok()?;
    // The task list and the project can use different spellings of
    // the same checkout (for example /var and /private/var on macOS).
    let relative = path.strip_prefix(root).ok().or_else(|| {
        let base = path.ancestors().find(|dir| dir.canonicalize().is_ok_and(|real| real == checkout))?;
        path.strip_prefix(base).ok()
    })?;
    if !relative.components().all(|part| matches!(part, std::path::Component::Normal(_))) {
        return None;
    }
    let expected = checkout.join(relative);
    if std::fs::canonicalize(path).ok()? != expected {
        return None;
    }
    let file = expected.symlink_metadata().ok()?;
    if !file.is_file() || shown.size != Some(file.len()) || shown.modified != file.modified().ok() {
        return None;
    }
    expected.into_os_string().into_string().ok()
}

/// Only current pictures enter the viewer. Removing an earlier tile must
/// never make a click open a different picture.
pub fn gallery(root: &str, pictures: &[crate::model::Artifact], clicked: &str) -> Option<(Vec<String>, usize)> {
    let mut selected = None;
    let mut paths = Vec::new();
    for picture in pictures {
        if let Some(real) = artifact(root, picture) {
            if picture.path == clicked {
                selected = Some(paths.len());
            }
            paths.push(real);
        }
    }
    Some((paths, selected?))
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
    fn an_artifact_click_checks_the_displayed_file_again() {
        let root = std::env::temp_dir().join(format!("coop-report-{}", std::process::id()));
        let dir = root.join("artifacts");
        std::fs::create_dir_all(&dir).unwrap();
        let path = dir.join("report.pdf");
        let checkout = root.to_str().unwrap();
        let read = || crate::model::read_files(&dir).remove(0);
        std::fs::write(&path, "first report").unwrap();
        let tile = read();
        let real = path.canonicalize().unwrap();
        assert_eq!(artifact(checkout, &tile).as_deref(), real.to_str());
        assert_eq!(artifact("", &tile), None);
        assert_eq!(artifact(root.join("other").to_str().unwrap(), &tile), None);
        std::fs::remove_file(&path).unwrap();
        assert_eq!(artifact(checkout, &tile), None);
        std::fs::write(&path, "the new report").unwrap();
        assert_eq!(artifact(checkout, &tile), None);
        let fresh = read();
        assert_eq!(artifact(checkout, &fresh).as_deref(), real.to_str());
        let alias = root.join("alias");
        std::os::unix::fs::symlink(&dir, &alias).unwrap();
        assert_eq!(artifact(alias.to_str().unwrap(), &fresh).as_deref(), real.to_str());
        let moved = dir.join("previous.pdf");
        std::fs::rename(&path, &moved).unwrap();
        std::os::unix::fs::symlink(&moved, &path).unwrap();
        assert_eq!(artifact(checkout, &fresh), None);
        std::fs::remove_dir_all(root).unwrap();
    }

    #[test]
    fn a_gallery_skips_stale_pictures_and_keeps_the_choice() {
        let dir = std::env::temp_dir().join(format!("coop-gallery-{}", std::process::id()));
        std::fs::create_dir_all(&dir).unwrap();
        let items = ["a.png", "b.png", "c.png"].map(|name| {
            let path = dir.join(name);
            std::fs::write(&path, name).unwrap();
            crate::model::Artifact::read(path.to_string_lossy())
        });
        let open = |i: usize| gallery(dir.to_str().unwrap(), &items, &items[i].path);
        assert_eq!(open(2).unwrap().1, 2);
        std::fs::remove_file(dir.join("a.png")).unwrap();
        assert!(open(0).is_none());
        let (paths, at) = open(2).unwrap();
        assert_eq!(paths.len(), 2);
        assert_eq!(at, 1);
        assert_eq!(Path::new(&paths[at]), dir.join("c.png").canonicalize().unwrap());
        std::fs::remove_dir_all(dir).unwrap();
    }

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
