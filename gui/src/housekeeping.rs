//! Once a day the window removes what its own caches, saved conversations and message
//! attachments no longer need. It removes only regular files, never follows a link, and leaves
//! anything it cannot read.
use std::collections::HashMap;
use std::fs;
use std::path::{Path, PathBuf};
use std::time::{Duration, SystemTime};

const DAY: Duration = Duration::from_secs(86_400);
/// How long a cached file may go unused before it is removed.
const UNUSED: Duration = Duration::from_secs(30 * 86_400);
/// How old a message attachment nothing names any more must be before it is removed.
const ATTACHED: Duration = Duration::from_secs(7 * 86_400);

/// At most once a day, on a thread of its own, sweeps `~/.cache/coop-gui`, the saved
/// conversations in `~/.local/state/coop-gui/threads`, where the window writes them, and each
/// known project's `.agent/tmp/attachments`.
pub fn daily() {
    let home = std::env::var("HOME").unwrap_or_default();
    if home.is_empty() {
        return;
    }
    let cache = PathBuf::from(&home).join(".cache/coop-gui");
    let threads = PathBuf::from(&home).join(".local/state/coop-gui/threads");
    let drafts = crate::live::state_dir().join("drafts.json");
    std::thread::spawn(move || {
        let stamp = cache.join("housekeeping");
        let now = SystemTime::now();
        if modified(&stamp).is_some_and(|at| now.duration_since(at).is_ok_and(|d| d < DAY)) {
            return;
        }
        // Stamped before the sweep, so two windows started together do not both sweep.
        if fs::create_dir_all(&cache).and_then(|_| fs::write(&stamp, "")).is_err() {
            return;
        }
        sweep(&cache, &threads, &drafts, now);
    });
}

/// Removes files in `diff`, `thumbs` and `run` unused for 30 days, status files whose project
/// is gone or that were unused for 30 days, thread files whose task folder is in none of its
/// project's queues, and then the attachments no remaining conversation or draft names.
fn sweep(cache: &Path, threads: &Path, drafts: &Path, now: SystemTime) {
    for name in ["diff", "thumbs", "run"] {
        remove_unused(&cache.join(name), now, 2);
    }
    let projects = statuses(&cache.join("status"), now);
    remove_finished_threads(threads, &projects);
    let folders: Vec<&String> = projects.values().map(|p| &p.0).collect();
    remove_unmentioned_attachments(&folders, threads, drafts, now);
}

fn modified(path: &Path) -> Option<SystemTime> {
    path.symlink_metadata().ok()?.modified().ok()
}

fn unused(at: Option<SystemTime>, now: SystemTime) -> bool {
    at.is_some_and(|at| now.duration_since(at).is_ok_and(|d| d > UNUSED))
}

/// Removes the regular files in `dir` and its real subfolders, `depth` levels down, that were
/// not written for 30 days, and the subfolders that leaves empty.
fn remove_unused(dir: &Path, now: SystemTime, depth: usize) {
    let Ok(entries) = fs::read_dir(dir) else { return };
    for entry in entries.flatten() {
        let (path, Ok(kind)) = (entry.path(), entry.file_type()) else { continue };
        let Ok(meta) = path.symlink_metadata() else { continue };
        if kind.is_file() && unused(meta.modified().ok(), now) {
            let _ = fs::remove_file(&path);
        } else if kind.is_dir() && depth > 1 {
            // Removing a file updates the folder's time, so its age is read first.
            let old = unused(meta.modified().ok(), now);
            remove_unused(&path, now, depth - 1);
            if old {
                // Fails, as it should, while the folder holds anything.
                let _ = fs::remove_dir(&path);
            }
        }
    }
}

/// Removes the saved project states whose project is gone or that were not written for 30
/// days. The projects that still exist, by the hash their thread files carry: their folder and
/// the roots of their queues.
fn statuses(dir: &Path, now: SystemTime) -> HashMap<String, (String, Vec<PathBuf>)> {
    let mut projects = HashMap::new();
    let Ok(entries) = fs::read_dir(dir) else { return projects };
    for entry in entries.flatten() {
        let path = entry.path();
        if !entry.file_type().is_ok_and(|k| k.is_file()) || path.extension().is_none_or(|e| e != "json") {
            continue;
        }
        let saved: Option<serde_json::Value> = fs::read(&path).ok().and_then(|b| serde_json::from_slice(&b).ok());
        let project = saved.as_ref().and_then(|v| v["project"].as_str()).filter(|p| !p.is_empty());
        let gone = project.is_some_and(|p| !Path::new(p).is_dir());
        if gone || unused(modified(&path), now) {
            let _ = fs::remove_file(&path);
        }
        if let (Some(project), Some(v), false) = (project, &saved, gone) {
            let roots = v["queues"].as_array().into_iter().flatten().filter_map(|q| q["root"].as_str()).map(PathBuf::from);
            projects.insert(format!("{:016x}", project_hash(project)), (project.to_string(), roots.collect()));
        }
    }
    projects
}

/// The hash a thread file's name starts with, as the window names them. Were the two ever to
/// differ, no thread file would match a project, and none would be removed.
fn project_hash(dir: &str) -> u64 {
    dir.bytes().fold(0xcbf29ce484222325u64, |h, b| (h ^ b as u64).wrapping_mul(0x100000001b3))
}

/// Removes each task's saved conversation, `<hash>-<task id>.json`, whose task folder is in no
/// folder of its project's queues: not in todo, in progress, blocked, done or the backlog. A
/// project's own conversation and a fork's stay, and so does every file of a project whose
/// queues cannot all be read.
fn remove_finished_threads(dir: &Path, projects: &HashMap<String, (String, Vec<PathBuf>)>) {
    let Ok(entries) = fs::read_dir(dir) else { return };
    for entry in entries.flatten() {
        if !entry.file_type().is_ok_and(|k| k.is_file()) {
            continue;
        }
        let name = entry.file_name().to_string_lossy().into_owned();
        let Some((hash, id)) = name.strip_suffix(".json").and_then(|n| n.split_once('-')) else { continue };
        if id == "project" || id.starts_with("fork-") || id.is_empty() {
            continue;
        }
        let Some((_, roots)) = projects.get(hash).filter(|p| !p.1.is_empty()) else { continue };
        // Each queue's folders, as they are now. A queue that cannot be read keeps everything.
        let Some(folders) = roots.iter().map(|root| folders_of(root)).collect::<Option<Vec<_>>>() else { continue };
        if !folders.iter().flatten().any(|state| state.join(id).symlink_metadata().is_ok()) {
            let _ = fs::remove_file(entry.path());
        }
    }
}

/// The real folders in a queue's root: one per state, and the backlog.
fn folders_of(root: &Path) -> Option<Vec<PathBuf>> {
    let entries = fs::read_dir(root).ok()?;
    Some(entries.flatten().filter(|e| e.file_type().is_ok_and(|k| k.is_dir())).map(|e| e.path()).collect())
}

/// Removes the files in each project's `.agent/tmp/attachments` older than 7 days whose name no
/// saved conversation or draft holds. A fork's folder goes with its checkout and is not swept.
/// Nothing is removed when a conversation or the drafts cannot be read.
fn remove_unmentioned_attachments(projects: &[&String], threads: &Path, drafts: &Path, now: SystemTime) {
    // The old attachments first, then each saved file read once and let go: the sweep holds one
    // file's text at a time, however long the history.
    let mut unnamed = Vec::new();
    for project in projects {
        // Each folder on the way must be a real one, so a link cannot point the sweep elsewhere.
        let mut folder = PathBuf::from(project);
        let real = [".agent", "tmp", "attachments"].iter().all(|part| {
            folder.push(part);
            folder.symlink_metadata().is_ok_and(|m| m.is_dir())
        });
        let Some(entries) = real.then(|| fs::read_dir(&folder).ok()).flatten() else { continue };
        for entry in entries.flatten() {
            let at = entry.metadata().ok().and_then(|m| m.modified().ok());
            let old = at.is_some_and(|at| now.duration_since(at).is_ok_and(|d| d > ATTACHED));
            if entry.file_type().is_ok_and(|k| k.is_file()) && old {
                unnamed.push((entry.file_name().to_string_lossy().into_owned(), entry.path()));
            }
        }
    }
    if unnamed.is_empty() || !mentions(drafts, &mut unnamed, 0) || !mentions(threads, &mut unnamed, 6) {
        return;
    }
    for (_, path) in unnamed {
        let _ = fs::remove_file(path);
    }
}

/// Keeps in `unnamed` the attachments that a saved file, or every file in a folder and its real
/// subfolders `depth` levels down, does not name: as written, or as a JSON string unescaped.
/// False when something that exists cannot be read.
fn mentions(path: &Path, unnamed: &mut Vec<(String, PathBuf)>, depth: usize) -> bool {
    // Every old attachment is named somewhere, so nothing will be removed: reading more is moot.
    if unnamed.is_empty() {
        return true;
    }
    let meta = match path.symlink_metadata() {
        Ok(meta) => meta,
        // Nothing saved yet is nothing to keep.
        Err(e) => return e.kind() == std::io::ErrorKind::NotFound,
    };
    if meta.is_dir() && depth > 0 {
        let Ok(entries) = fs::read_dir(path) else { return false };
        return entries.into_iter().all(|e| e.is_ok_and(|e| mentions(&e.path(), unnamed, depth - 1)));
    }
    if !meta.is_file() {
        return true;
    }
    let Ok(bytes) = fs::read(path) else { return false };
    let mut said = String::from_utf8_lossy(&bytes).into_owned();
    if let Ok(v) = serde_json::from_slice::<serde_json::Value>(&bytes) {
        strings(&v, &mut said);
    }
    unnamed.retain(|(name, _)| !said.contains(name.as_str()));
    true
}

fn strings(v: &serde_json::Value, said: &mut String) {
    match v {
        serde_json::Value::String(s) => {
            said.push('\n');
            said.push_str(s);
        }
        serde_json::Value::Array(items) => items.iter().for_each(|i| strings(i, said)),
        serde_json::Value::Object(map) => map.values().for_each(|i| strings(i, said)),
        _ => {}
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn scratch(name: &str) -> PathBuf {
        let dir = std::env::temp_dir().join(format!("coop-gui-housekeeping-{name}-{}", std::process::id()));
        let _ = fs::remove_dir_all(&dir);
        fs::create_dir_all(&dir).unwrap();
        dir
    }

    /// Writes a file, dated `days` ago.
    fn file(path: &Path, body: &str, days: u64, now: SystemTime) {
        fs::create_dir_all(path.parent().unwrap()).unwrap();
        fs::write(path, body).unwrap();
        let at = now - Duration::from_secs(days * 86_400);
        fs::File::options().write(true).open(path).unwrap().set_modified(at).unwrap();
    }

    fn date(path: &Path, days: u64, now: SystemTime) {
        let at = now - Duration::from_secs(days * 86_400);
        fs::File::open(path).unwrap().set_modified(at).unwrap();
    }

    #[test]
    fn a_cached_file_unused_for_thirty_days_goes_and_a_recent_one_stays() {
        let root = scratch("cache");
        let (cache, now) = (root.join("cache"), SystemTime::now());
        file(&cache.join("diff/old.png"), "", 31, now);
        file(&cache.join("diff/new.png"), "", 29, now);
        file(&cache.join("run/merge-1-1.log"), "", 40, now);
        file(&cache.join("run/coop-2.command"), "", 1, now);
        file(&cache.join("thumbs/aaaa/old.pdf.png"), "", 31, now);
        date(&cache.join("thumbs/aaaa"), 31, now);
        file(&cache.join("thumbs/bbbb/new.pdf.png"), "", 2, now);
        // A link is never followed, nor removed.
        file(&root.join("elsewhere/kept.png"), "", 90, now);
        std::os::unix::fs::symlink(root.join("elsewhere"), cache.join("thumbs/link")).unwrap();
        std::os::unix::fs::symlink(root.join("elsewhere/kept.png"), cache.join("diff/link.png")).unwrap();
        sweep(&cache, &root.join("threads"), &root.join("drafts.json"), now);
        let there = |p: &str| cache.join(p).symlink_metadata().is_ok();
        assert!(!there("diff/old.png") && there("diff/new.png"));
        assert!(!there("run/merge-1-1.log") && there("run/coop-2.command"));
        assert!(!there("thumbs/aaaa") && there("thumbs/bbbb/new.pdf.png"));
        assert!(there("thumbs/link") && there("diff/link.png") && root.join("elsewhere/kept.png").is_file());
        let _ = fs::remove_dir_all(&root);
    }

    #[test]
    fn a_status_file_goes_with_its_project_or_after_thirty_days_unused() {
        let root = scratch("status");
        let (cache, now) = (root.join("cache"), SystemTime::now());
        let project = root.join("project");
        fs::create_dir_all(&project).unwrap();
        let saved = |p: &Path| format!(r#"{{"project":"{}","queues":[]}}"#, p.display());
        file(&cache.join("status/1.json"), &saved(&project), 1, now);
        file(&cache.join("status/2.json"), &saved(&root.join("gone")), 1, now);
        file(&cache.join("status/3.json"), &saved(&project), 31, now);
        file(&cache.join("status/projects.txt"), "", 60, now);
        sweep(&cache, &root.join("threads"), &root.join("drafts.json"), now);
        let there = |p: &str| cache.join("status").join(p).exists();
        assert!(there("1.json") && !there("2.json") && !there("3.json") && there("projects.txt"));
        let _ = fs::remove_dir_all(&root);
    }

    /// The names in a folder, sorted.
    fn listing(dir: &Path) -> Vec<String> {
        let mut names: Vec<String> = fs::read_dir(dir).unwrap().flatten().map(|e| e.file_name().to_string_lossy().into_owned()).collect();
        names.sort();
        names
    }

    #[test]
    fn an_attachment_goes_a_week_after_no_conversation_or_draft_names_it() {
        let root = scratch("attachments");
        let (cache, threads, drafts, now) = (root.join("cache"), root.join("threads"), root.join("drafts.json"), SystemTime::now());
        let project = root.join("project");
        let folder = project.join(".agent/tmp/attachments");
        let text = format!(r#"{{"project":"{}","queues":[]}}"#, project.display());
        file(&cache.join("status/a.json"), &text, 1, now);
        // A name JSON has to escape is still found.
        let drafted = "drafted \"one\".png";
        file(&folder.join("named.png"), "", 10, now);
        file(&folder.join(drafted), "", 10, now);
        file(&folder.join("unnamed.png"), "", 10, now);
        file(&folder.join("today.png"), "", 0, now);
        // Outside the attachments folder nothing is touched, and a link is never removed.
        file(&project.join(".agent/tmp/other.png"), "", 30, now);
        std::os::unix::fs::symlink(project.join(".agent/tmp/other.png"), folder.join("link.png")).unwrap();
        let said = "Look at [@named.png](.agent/tmp/attachments/named.png)";
        file(&threads.join("00000000000000aa-project.json"), &serde_json::json!({"items": [said]}).to_string(), 0, now);
        let draft = serde_json::json!({"drafts": [{"files": [[drafted, folder.join(drafted)]]}]});
        file(&drafts, &draft.to_string(), 0, now);
        let before = listing(&folder);
        sweep(&cache, &threads, &drafts, now);
        let after = listing(&folder);
        println!("before: {before:?}\nafter:  {after:?}");
        assert_eq!(before, [drafted, "link.png", "named.png", "today.png", "unnamed.png"]);
        assert_eq!(after, [drafted, "link.png", "named.png", "today.png"]);
        assert!(project.join(".agent/tmp/other.png").is_file());
        // A conversation that cannot be read keeps every attachment.
        file(&folder.join("unnamed.png"), "", 10, now);
        fs::remove_file(&drafts).unwrap();
        fs::create_dir_all(threads.join("nested")).unwrap();
        fs::write(threads.join("nested/a.json"), "{}").unwrap();
        fs::set_permissions(threads.join("nested/a.json"), std::os::unix::fs::PermissionsExt::from_mode(0o000)).unwrap();
        sweep(&cache, &threads, &drafts, now);
        assert!(folder.join("unnamed.png").is_file() && folder.join(drafted).is_file());
        // Once it can be read, what nothing names goes, now the draft that named one is gone too.
        fs::remove_file(threads.join("nested/a.json")).unwrap();
        sweep(&cache, &threads, &drafts, now);
        assert_eq!(listing(&folder), ["link.png", "named.png", "today.png"]);
        let _ = fs::remove_dir_all(&root);
    }

    #[test]
    fn a_thread_file_goes_only_when_its_task_is_in_no_folder_of_its_queues() {
        let root = scratch("threads");
        let (cache, threads, now) = (root.join("cache"), root.join("threads"), SystemTime::now());
        let project = root.join("project");
        let queue = project.join(".agent/tasks");
        for state in ["00_todo", "10_in_progress", "50_blocked", "99_done", "xx_backlog"] {
            fs::create_dir_all(queue.join(state)).unwrap();
        }
        fs::create_dir_all(queue.join("99_done/2026-12-01-done")).unwrap();
        fs::create_dir_all(queue.join("xx_backlog/2026-12-02-idea")).unwrap();
        let text = format!(r#"{{"project":"{}","queues":[{{"root":"{}"}}]}}"#, project.display(), queue.display());
        file(&cache.join("status/a.json"), &text, 1, now);
        let hash = format!("{:016x}", project_hash(&project.to_string_lossy()));
        for id in ["2026-12-01-done", "2026-12-02-idea", "2026-12-03-removed", "project", "fork-search"] {
            file(&threads.join(format!("{hash}-{id}.json")), "{}", 0, now);
        }
        // A project the window has no saved state for keeps its conversations.
        file(&threads.join("00000000000000ff-2026-12-04-unknown.json"), "{}", 0, now);
        sweep(&cache, &threads, &root.join("drafts.json"), now);
        let there = |name: &str| threads.join(name).exists();
        assert!(there(&format!("{hash}-2026-12-01-done.json")) && there(&format!("{hash}-2026-12-02-idea.json")));
        assert!(!there(&format!("{hash}-2026-12-03-removed.json")));
        assert!(there(&format!("{hash}-project.json")) && there(&format!("{hash}-fork-search.json")));
        assert!(there("00000000000000ff-2026-12-04-unknown.json"));
        // A queue that cannot be read removes nothing.
        file(&threads.join(format!("{hash}-2026-12-05-later.json")), "{}", 0, now);
        fs::rename(&queue, project.join(".agent/moved")).unwrap();
        sweep(&cache, &threads, &root.join("drafts.json"), now);
        assert!(there(&format!("{hash}-2026-12-05-later.json")));
        let _ = fs::remove_dir_all(&root);
    }
}
