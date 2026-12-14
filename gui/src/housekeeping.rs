//! Once a day the window removes what its own caches and saved conversations no longer need.
//! It removes only regular files, never follows a link, and leaves anything it cannot read.
use std::collections::HashMap;
use std::fs;
use std::path::{Path, PathBuf};
use std::time::{Duration, SystemTime};

const DAY: Duration = Duration::from_secs(86_400);
/// How long a cached file may go unused before it is removed.
const UNUSED: Duration = Duration::from_secs(30 * 86_400);

/// At most once a day, on a thread of its own, sweeps `~/.cache/coop-gui` and the saved
/// conversations in `~/.local/state/coop-gui/threads`, where the window writes them.
pub fn daily() {
    let home = std::env::var("HOME").unwrap_or_default();
    if home.is_empty() {
        return;
    }
    let cache = PathBuf::from(&home).join(".cache/coop-gui");
    let threads = PathBuf::from(&home).join(".local/state/coop-gui/threads");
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
        sweep(&cache, &threads, now);
    });
}

/// Removes files in `diff`, `thumbs` and `run` unused for 30 days, status files whose project
/// is gone or that were unused for 30 days, and thread files whose task folder is in none of
/// its project's queues.
fn sweep(cache: &Path, threads: &Path, now: SystemTime) {
    for name in ["diff", "thumbs", "run"] {
        remove_unused(&cache.join(name), now, 2);
    }
    let projects = statuses(&cache.join("status"), now);
    remove_finished_threads(threads, &projects);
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
/// days. The projects that still exist, by the hash their thread files carry, with the roots
/// of their queues.
fn statuses(dir: &Path, now: SystemTime) -> HashMap<String, Vec<PathBuf>> {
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
            projects.insert(format!("{:016x}", project_hash(project)), roots.collect());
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
fn remove_finished_threads(dir: &Path, projects: &HashMap<String, Vec<PathBuf>>) {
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
        let Some(roots) = projects.get(hash).filter(|r| !r.is_empty()) else { continue };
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
        sweep(&cache, &root.join("threads"), now);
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
        sweep(&cache, &root.join("threads"), now);
        let there = |p: &str| cache.join("status").join(p).exists();
        assert!(there("1.json") && !there("2.json") && !there("3.json") && there("projects.txt"));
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
        sweep(&cache, &threads, now);
        let there = |name: &str| threads.join(name).exists();
        assert!(there(&format!("{hash}-2026-12-01-done.json")) && there(&format!("{hash}-2026-12-02-idea.json")));
        assert!(!there(&format!("{hash}-2026-12-03-removed.json")));
        assert!(there(&format!("{hash}-project.json")) && there(&format!("{hash}-fork-search.json")));
        assert!(there("00000000000000ff-2026-12-04-unknown.json"));
        // A queue that cannot be read removes nothing.
        file(&threads.join(format!("{hash}-2026-12-05-later.json")), "{}", 0, now);
        fs::rename(&queue, project.join(".agent/moved")).unwrap();
        sweep(&cache, &threads, now);
        assert!(there(&format!("{hash}-2026-12-05-later.json")));
        let _ = fs::remove_dir_all(&root);
    }
}
