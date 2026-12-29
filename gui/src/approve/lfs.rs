//! The Git LFS files whose contents boxes do not get, as `coop lfs --json` lists them.
//!
//! A release is `coop lfs release <sha256> --digest <digest> --yes` for one entry the panel shows. The
//! digest names the project, the hash and its files, so coop refuses it once the entry changed.
use super::{Session, list};
use serde_json::Value;
use std::sync::Arc;

#[derive(Clone, Default)]
pub struct LfsFile {
    pub hash: String,
    /// The files of the current commit that point to it, as coop prints them for a person.
    pub paths: Vec<String>,
    digest: String,
}

#[derive(Clone, Default)]
pub struct LfsFiles {
    pub files: Vec<LfsFile>,
    /// coop listed them, or said why not.
    pub read: bool,
    pub unread: Option<String>,
    /// Why boxes get every Git LFS file of the project as a pointer for now: coop cannot read a fork.
    pub waiting: Option<String>,
    /// The hash coop is releasing now, and why it refused the last one.
    pub busy: Option<String>,
    pub failed: Option<String>,
    /// The arguments of the last release, for the self-test.
    pub args: Vec<String>,
}

impl LfsFiles {
    /// The files the panel draws, and how many it folds. A file that is drawn can be released, so its row
    /// shows every path.
    pub fn drawn(&self, open: bool, most: usize) -> (&[LfsFile], usize) {
        let short = self.files.len().min(most);
        (if open { &self.files } else { &self.files[..short] }, self.files.len() - short)
    }

    /// Whether the panel has nothing to say about Git LFS.
    pub fn is_empty(&self) -> bool {
        self.files.is_empty() && self.unread.is_none() && self.waiting.is_none() && self.failed.is_none()
    }

    fn take(&mut self, doc: Result<Value, String>) {
        self.read = true;
        self.waiting = doc.as_ref().ok().and_then(|doc| doc["waiting"].as_str()).map(String::from);
        (self.files, self.unread) = match doc.and_then(|doc| entries(&doc)) {
            Ok(files) => (files, None),
            Err(why) => (Vec::new(), Some(why)),
        };
    }
}

/// What `coop lfs --json` lists. An entry the panel could not show in full would be released unseen, so
/// one is an error.
fn entries(doc: &Value) -> Result<Vec<LfsFile>, String> {
    let texts = |entry: &Value, key: &str| list(entry, key).iter().filter_map(Value::as_str).map(String::from).collect::<Vec<_>>();
    let word = |entry: &Value, key: &str| entry[key].as_str().unwrap_or_default().to_string();
    list(doc, "withheld")
        .iter()
        .map(|entry| {
            let file = LfsFile { hash: word(entry, "sha256"), paths: texts(entry, "paths_display"), digest: word(entry, "digest") };
            let whole = !file.hash.is_empty() && !file.digest.is_empty() && file.paths.len() == list(entry, "paths").len();
            whole.then_some(file).ok_or_else(|| "co:op printed a list this panel cannot show in full.".to_string())
        })
        .collect()
}

impl Session {
    /// Lists the files with `coop lfs --json`, in the background.
    pub fn read_lfs(self: &Arc<Session>) {
        let shared = self.clone();
        std::thread::spawn(move || {
            let listed = shared.list_lfs();
            shared.lock().lfs.take(listed);
        });
    }

    /// The same for a session that runs no command, from the simulated data.
    pub fn simulate_lfs(&self, doc: &Value) {
        self.lock().lfs.take(Ok(doc.clone()));
    }

    fn list_lfs(&self) -> Result<Value, String> {
        let stdout = self.lfs(&["lfs", "--json"])?;
        serde_json::from_str(&stdout).map_err(|_| "coop lfs --json printed no list.".to_string())
    }

    fn lfs(&self, args: &[&str]) -> Result<String, String> {
        match self.coop(args) {
            Ok((true, stdout, _)) => Ok(stdout),
            Ok((false, stdout, stderr)) => {
                Err(crate::model::command_failure(stdout.as_bytes(), stderr.as_bytes()).unwrap_or_else(|| "coop lfs failed.".into()))
            }
            Err(err) => Err(format!("Could not run coop: {err}")),
        }
    }

    /// Gives new boxes the contents of one listed file, then lists the files again.
    pub fn release_lfs(self: &Arc<Session>, hash: &str) {
        let args = {
            let mut state = self.lock();
            let lfs = &mut state.lfs;
            let Some(file) = lfs.files.iter().find(|f| f.hash == hash).filter(|_| lfs.busy.is_none()) else { return };
            let args = ["lfs", "release", &file.hash, "--digest", &file.digest, "--yes"].map(String::from);
            lfs.args = args.to_vec();
            lfs.failed = None;
            if self.dir.is_empty() {
                lfs.files.retain(|f| f.hash != hash);
                return;
            }
            lfs.busy = Some(hash.to_string());
            args
        };
        let shared = self.clone();
        std::thread::spawn(move || {
            let failed = shared.lfs(&args.each_ref().map(String::as_str)).err();
            let listed = shared.list_lfs();
            let mut state = shared.lock();
            state.lfs.busy = None;
            state.lfs.failed = failed;
            state.lfs.take(listed);
        });
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use serde_json::json;

    fn wait_for(session: &Session, ready: impl Fn(&LfsFiles) -> bool) -> LfsFiles {
        for _ in 0..500 {
            let lfs = session.review().lfs;
            if ready(&lfs) {
                return lfs;
            }
            std::thread::sleep(std::time::Duration::from_millis(20));
        }
        panic!("coop never answered");
    }

    /// A release names the hash and digest the panel listed. When coop refuses it, the panel lists the
    /// entry as it is now, and the next release names that one.
    #[test]
    fn a_release_names_the_listed_entry() {
        use std::os::unix::fs::PermissionsExt;
        let dir = std::env::temp_dir().join(format!("coop-gui-lfs-{}", std::process::id()));
        let _ = std::fs::remove_dir_all(&dir);
        std::fs::create_dir_all(&dir).unwrap();
        std::fs::write(
            dir.join("coop"),
            r#"#!/bin/sh
d=$(dirname "$0")
case "$*" in
  "lfs --json") if [ -f "$d/released" ]; then echo '{"version":1,"withheld":[]}'
    elif [ -f "$d/changed" ]; then echo '{"version":1,"withheld":[{"sha256":"aa","paths":["a.bin","b.bin"],"paths_display":["a.bin","b.bin"],"digest":"two"}]}'
    else echo '{"version":1,"withheld":[{"sha256":"aa","paths":["a.bin"],"paths_display":["a.bin"],"digest":"one"}]}'; fi ;;
  "lfs release aa --digest one --yes") touch "$d/changed"; echo "✗ The Git LFS file changed after you reviewed it, so nothing was released" >&2; exit 1 ;;
  "lfs release aa --digest two --yes") touch "$d/released" ;;
  "approve --json") echo '{"version":2,"project":"/p","pending":false}' ;;
  "net settings --json") echo '{"mode":"filtered","services":true,"from_mode":"filtered","from_services":true}' ;;
  *) echo "unexpected: $*" >&2; exit 2 ;;
esac
"#,
        )
        .unwrap();
        std::fs::set_permissions(dir.join("coop"), std::fs::Permissions::from_mode(0o755)).unwrap();
        let session = Session::start_with("p", dir.to_str().unwrap(), dir.join("coop"));
        assert!(!session.review().lfs.read, "a review that is not about hidden files lists none");
        session.read_lfs();
        assert_eq!(wait_for(&session, |l| l.read).files[0].paths, ["a.bin"]);
        session.release_lfs("bb");
        assert!(session.review().lfs.args.is_empty(), "a hash that is not listed was released");
        session.release_lfs("aa");
        let refused = wait_for(&session, |l| l.busy.is_none());
        assert!(refused.failed.unwrap().contains("changed after you reviewed it"));
        assert_eq!(refused.files[0].paths, ["a.bin", "b.bin"]);
        session.release_lfs("aa");
        let released = wait_for(&session, |l| l.busy.is_none());
        assert!(released.is_empty());
        assert_eq!(released.args, ["lfs", "release", "aa", "--digest", "two", "--yes"]);
        let _ = std::fs::remove_dir_all(dir);
    }

    /// The reason that every file waits stands beside the list, also when the list is empty.
    #[test]
    fn an_unreadable_fork_is_named_beside_the_list() {
        let mut lfs = LfsFiles::default();
        let listed = json!([{"sha256": "aa", "paths": ["a.bin"], "paths_display": ["a.bin"], "digest": "d"}]);
        lfs.take(Ok(json!({"withheld": listed, "waiting": "fork perf"})));
        assert_eq!((lfs.files.len(), lfs.waiting.as_deref()), (1, Some("fork perf")));
        lfs.take(Ok(json!({"withheld": [], "waiting": "fork perf"})));
        assert!(!lfs.is_empty());
        lfs.take(Ok(json!({"withheld": []})));
        assert!(lfs.is_empty());
    }

    /// Only whole files fold: the paths of one that can be released are never left out.
    #[test]
    fn a_fold_leaves_out_files_and_never_paths() {
        let file = |hash: String, paths: usize| LfsFile { hash, paths: (0..paths).map(|i| format!("{i}.bin")).collect(), digest: "d".into() };
        let many = LfsFiles { files: vec![file("aa".into(), 9)], ..Default::default() };
        let (files, folded) = many.drawn(false, 6);
        assert_eq!((files.len(), files[0].paths.len(), folded), (1, 9, 0));
        let long = LfsFiles { files: (0..8).map(|i| file(i.to_string(), 9)).collect(), ..Default::default() };
        let count = |open: bool| (long.drawn(open, 6).0.len(), long.drawn(open, 6).1);
        assert_eq!((count(false), count(true)), ((6, 2), (8, 2)));
    }

    #[test]
    fn an_entry_that_cannot_be_shown_is_not_offered() {
        let entry = |shown: Value, digest: &str| json!({"withheld": [{"sha256": "aa", "paths": ["a.bin"], "paths_display": shown, "digest": digest}]});
        assert_eq!(entries(&entry(json!(["a.bin"]), "d")).unwrap().len(), 1);
        assert!(entries(&entry(json!([]), "d")).is_err() && entries(&entry(json!(["a.bin"]), "")).is_err());
        assert!(entries(&json!({"withheld": []})).unwrap().is_empty());
    }
}
