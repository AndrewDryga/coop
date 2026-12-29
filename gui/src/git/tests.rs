//! Each program a repository's `.git` can name is planted in a scratch repository, every git
//! entry point of the app is driven against it, and none may run. The same plants then run under
//! plain git, so a plant that could never fire cannot pass for a protection.

use super::*;
use std::cell::RefCell;
use std::collections::BTreeSet;
use std::net::TcpListener;
use std::process::Output;

thread_local! {
    static PERSON: RefCell<Option<PathBuf>> = const { RefCell::new(None) };
    static LFS: RefCell<Option<PathBuf>> = const { RefCell::new(None) };
    static BETWEEN: RefCell<Option<Box<dyn FnMut(&str)>>> = const { RefCell::new(None) };
}

/// What a test does in `locate` at each named step of proving a pointer's git dir: "open" before
/// the git dir is opened, "opened" after, "backlink" before the backlink is read.
pub(crate) fn between_proofs(step: &str) {
    let hook = BETWEEN.with(|b| b.borrow_mut().take());
    if let Some(mut run) = hook {
        run(step);
        BETWEEN.with(|b| {
            b.borrow_mut().get_or_insert(run);
        });
    }
}

/// The git-lfs a test put on the app's path: none, unless the test gives one.
pub(crate) fn lfs_program() -> Option<PathBuf> {
    LFS.with(|p| p.borrow().clone())
}

/// The person's global config in a test: none, unless the test gives one. No test reads the
/// global or system config of the person running it.
pub(crate) fn person_config() -> PathBuf {
    PERSON.with(|p| p.borrow().clone()).unwrap_or_else(|| PathBuf::from("/dev/null"))
}

/// Gives the test's thread a person whose transfers to a folder here go over ssh, as theirs would go
/// to a server: the app takes no local path. Their global config names a stand-in ssh that runs the
/// git command on this Mac, and rewrites a path or `file://` url to `ssh://localhost`. `extra` is
/// more of their config. Returns the config file, which the test may add to.
pub(crate) fn person_over_ssh(name: &str, extra: &str) -> PathBuf {
    let base = root().unwrap().parent().unwrap().to_path_buf();
    let ssh = base.join("ssh");
    static SSH: OnceLock<()> = OnceLock::new();
    SSH.get_or_init(|| {
        let tmp = base.join(format!("ssh.{}", std::process::id()));
        write_program(&tmp, "for last; do :; done\nexec /bin/sh -c \"git ${last#git-}\"");
        std::fs::rename(&tmp, &ssh).unwrap();
    });
    let config = base.join(format!("person-{name}.gitconfig"));
    let over = format!("[core]\n\tsshCommand = {}\n[ssh]\n\tvariant = simple\n", ssh.display());
    let over = over + "[url \"ssh://localhost/\"]\n\tinsteadOf = /\n\tinsteadOf = file:///\n";
    std::fs::write(&config, over + extra).unwrap();
    PERSON.with(|p| *p.borrow_mut() = Some(config.clone()));
    config
}

/// Every program the scratch repository names, and what each does after it leaves its mark.
const PROGRAMS: [(&str, &str); 14] = [
    ("fsmonitor", "exit 1"),
    ("textconv", "exec cat \"$1\""),
    ("extdiff", "exit 0"),
    ("filter", "exec cat"),
    ("merge", "exit 1"),
    ("ssh", "exit 1"),
    ("gitproxy", "exit 1"),
    ("credential", "exit 0"),
    ("askpass", "echo x"),
    ("pager", "exec cat"),
    ("uploadpack", "exec git upload-pack \"$@\""),
    ("editor", "exit 0"),
    ("gpg", "exit 1"),
    ("person-credential", "exit 0"),
];

/// The hooks planted; each leaves `hook-<name>`.
const HOOKS: [&str; 8] =
    ["post-checkout", "post-merge", "reference-transaction", "pre-push", "pre-rebase", "post-rewrite", "pre-commit", "post-commit"];

pub(super) struct Scratch {
    pub(super) dir: PathBuf,
    marks: PathBuf,
    bin: PathBuf,
}

impl Drop for Scratch {
    fn drop(&mut self) {
        let _ = std::fs::remove_dir_all(&self.dir);
        // The views of its repositories go with them.
        sweep_now();
    }
}

pub(super) fn write_program(path: &Path, body: &str) {
    std::fs::write(path, format!("#!/bin/sh\n{body}\n")).unwrap();
    std::fs::set_permissions(path, std::os::unix::fs::PermissionsExt::from_mode(0o755)).unwrap();
}

impl Scratch {
    pub(super) fn new(name: &str) -> Scratch {
        let dir = std::env::temp_dir().join(format!("coop-gui-plant-{name}-{}", std::process::id()));
        let _ = std::fs::remove_dir_all(&dir);
        let (marks, bin) = (dir.join("marks"), dir.join("bin"));
        std::fs::create_dir_all(&marks).unwrap();
        std::fs::create_dir_all(&bin).unwrap();
        for (program, then) in PROGRAMS {
            write_program(&bin.join(program), &format!("touch '{}'\n{then}", marks.join(program).display()));
        }
        Scratch { dir: std::fs::canonicalize(&dir).unwrap(), marks, bin }
    }

    fn signing_key(&self) -> PathBuf {
        let key = self.dir.join("host");
        assert!(Command::new("ssh-keygen").args(["-q", "-t", "ed25519", "-N", "", "-f"]).arg(&key).status().unwrap().success());
        let config = self.dir.join("host.gitconfig");
        std::fs::write(&config, format!("[gpg]\n\tformat = ssh\n[user]\n\tsigningKey = {}\n", key.display())).unwrap();
        PERSON.with(|p| *p.borrow_mut() = Some(config));
        key
    }

    fn program(&self, name: &str) -> String {
        self.bin.join(name).to_string_lossy().into_owned()
    }

    /// The marks left so far, emptied.
    fn take(&self) -> BTreeSet<String> {
        let mut ran = BTreeSet::new();
        for entry in std::fs::read_dir(&self.marks).unwrap().flatten() {
            ran.insert(entry.file_name().to_string_lossy().into_owned());
            std::fs::remove_file(entry.path()).unwrap();
        }
        ran
    }

    /// Plain git, as a person types it, with no config of the person's own.
    fn plain(&self, at: &Path, args: &[&str]) -> Output {
        let mut cmd = Command::new(git());
        for k in LOCATORS.iter().chain(&["GIT_ASKPASS", "SSH_ASKPASS", "GIT_SSH_COMMAND", "GIT_SSH", "GIT_PAGER", "GIT_EDITOR"]) {
            cmd.env_remove(k);
        }
        cmd.args(["-c", "user.name=Pat Doe", "-c", "user.email=pat@example.invalid", "-c", "init.defaultBranch=main"])
            .args(args)
            .current_dir(at)
            .env("GIT_CONFIG_NOSYSTEM", "1")
            .env("GIT_CONFIG_GLOBAL", "/dev/null")
            .env("GIT_TERMINAL_PROMPT", "0")
            .env("LC_ALL", "C")
            .env("PATH", crate::live::child_path())
            .stdin(Stdio::null())
            .output()
            .unwrap()
    }

    /// Plain git for the test's own steps, which keeps the plants from running: it knows their names.
    pub(super) fn ok(&self, at: &Path, args: &[&str]) -> String {
        let quiet =
            ["commit.gpgsign=false", "core.hooksPath=/dev/null", "core.fsmonitor=false", "filter.evil.clean=cat", "filter.evil.smudge=cat"];
        let quiet: Vec<&str> = quiet.iter().flat_map(|c| ["-c", c]).collect();
        let out = self.plain(at, &[&quiet[..], args].concat());
        assert!(out.status.success(), "git {args:?}: {}", String::from_utf8_lossy(&out.stderr));
        String::from_utf8_lossy(&out.stdout).trim().to_string()
    }

    /// Names every program in `repo`'s config, its info/attributes and its hooks.
    fn plant(&self, repo: &Path) {
        let p = |n: &str| self.program(n);
        let settings = [
            ("core.fsmonitor", p("fsmonitor")),
            ("diff.evil.textconv", p("textconv")),
            ("diff.evil.command", p("extdiff")),
            ("diff.external", p("extdiff")),
            ("filter.evil.clean", p("filter")),
            ("filter.evil.smudge", p("filter")),
            ("merge.evil.driver", format!("{} %O %A %B", p("merge"))),
            ("core.sshCommand", p("ssh")),
            ("core.gitProxy", p("gitproxy")),
            ("credential.helper", p("credential")),
            ("core.askPass", p("askpass")),
            ("core.pager", p("pager")),
            ("remote.origin.uploadpack", p("uploadpack")),
            ("core.editor", p("editor")),
            ("sequence.editor", p("editor")),
            ("gpg.program", p("gpg")),
            ("commit.gpgsign", "true".into()),
        ];
        for (key, value) in settings {
            self.ok(repo, &["config", key, &value]);
        }
        let git_dir = PathBuf::from(self.ok(repo, &["rev-parse", "--absolute-git-dir"]));
        std::fs::create_dir_all(git_dir.join("info")).unwrap();
        std::fs::write(git_dir.join("info/attributes"), "*.txt diff=evil filter=evil merge=evil\n").unwrap();
        std::fs::create_dir_all(git_dir.join("hooks")).unwrap();
        for hook in HOOKS {
            write_program(&git_dir.join("hooks").join(hook), &format!("touch '{}'", self.marks.join(format!("hook-{hook}")).display()));
        }
    }
}

/// A server that answers every request with "401, sign in", so git asks for a password.
fn asks_for_a_password() -> u16 {
    let listener = TcpListener::bind("127.0.0.1:0").unwrap();
    let port = listener.local_addr().unwrap().port();
    std::thread::spawn(move || {
        for stream in listener.incoming().flatten() {
            let mut stream = stream;
            let mut seen = Vec::new();
            let mut buf = [0u8; 1024];
            while !seen.windows(4).any(|w| w == b"\r\n\r\n") {
                match stream.read(&mut buf) {
                    Ok(0) | Err(_) => break,
                    Ok(n) => seen.extend_from_slice(&buf[..n]),
                }
            }
            let reply = "HTTP/1.1 401 Unauthorized\r\nWWW-Authenticate: Basic realm=\"x\"\r\n\
                         Content-Length: 0\r\nConnection: close\r\n\r\n";
            let _ = stream.write_all(reply.as_bytes());
        }
    });
    port
}

/// Runs `argv` in the window's console, as a person's Push or Fetch the full history does, and
/// waits for it to end.
fn in_console(dir: &Path, argv: &[&str]) -> Option<i32> {
    let argv: Vec<String> = argv.iter().map(|a| a.to_string()).collect();
    let (child, terminal, run) = crate::live::spawn_in_terminal(&dir.to_string_lossy(), &argv, false).unwrap();
    let text = Mutex::new(crate::live::ConsoleText::default());
    crate::live::read_terminal(child, terminal, &text);
    drop(run);
    text.lock().unwrap().exit
}

#[test]
fn no_app_git_runs_a_program_the_repository_names() {
    let s = Scratch::new("all");
    let (origin, work, other) = (s.dir.join("origin.git"), s.dir.join("work"), s.dir.join("other"));
    s.ok(&s.dir, &["init", "-q", "--bare", "origin.git"]);
    s.ok(&s.dir, &["clone", "-q", "origin.git", "work"]);
    s.ok(&s.dir, &["clone", "-q", "origin.git", "other"]);
    std::fs::write(work.join("a.txt"), "one\ntwo\n").unwrap();
    s.ok(&work, &["add", "a.txt"]);
    s.ok(&work, &["commit", "-q", "-m", "First", "-m", "Coop-Task: t1"]);
    s.ok(&work, &["tag", "v1.0.0"]);
    s.ok(&work, &["push", "-q", "-u", "origin", "HEAD:main"]);
    s.ok(&work, &["remote", "set-head", "origin", "main"]);
    s.ok(&work, &["worktree", "add", "-q", "../wt"]);
    s.ok(&other, &["pull", "-q", "origin", "main"]);
    std::fs::write(other.join("b.txt"), "theirs\n").unwrap();
    s.ok(&other, &["add", "b.txt"]);
    s.ok(&other, &["commit", "-q", "-m", "Second"]);
    s.ok(&other, &["push", "-q", "origin", "HEAD:main"]);
    std::fs::write(work.join("c.txt"), "mine\n").unwrap();
    s.ok(&work, &["add", "c.txt"]);
    s.ok(&work, &["commit", "-q", "-m", "Mine", "-m", "Coop-Task: t2"]);
    s.plant(&work);
    // The worktree and the checkout each hold a change a clean filter would read.
    std::fs::write(s.dir.join("wt/a.txt"), "changed\n").unwrap();
    std::fs::write(work.join("a.txt"), "one\ntwo\nthree\n").unwrap();
    let person = person_over_ssh("all", "[user]\n\tname = Pat Doe\n\temail = pat@example.invalid\n");
    s.take();

    // The readers, with the argv the app gives each.
    let path = work.to_string_lossy().into_owned();
    let head = s.ok(&work, &["rev-parse", "HEAD"]);
    let first = s.ok(&work, &["rev-parse", "HEAD~1"]);
    let format = "--format=%x1e%H%x1f%ct%x1f%s%x1f%(trailers:key=Coop-Task,valueonly,separator=%x20)%x1f%at%x1f%an";
    let reads: Vec<Vec<&str>> = vec![
        vec!["log", "--since=15 days ago", "--grep=^Coop-Task:", "--numstat", "--diff-merges=first-parent"]
            .into_iter()
            .chain(["--no-textconv", "--no-ext-diff", format, &head, "--"])
            .collect(),
        vec!["log", "--skip=0", "--max-count=61", "--numstat", "--no-textconv", "--no-ext-diff", format, &head, "--"],
        vec!["name-rev", "--tags", "--name-only", &head, &first],
        vec!["rev-list", "@{upstream}..HEAD", "--"],
        vec!["for-each-ref", "--format=%(refname)%1f%(objecttype)", "refs/tags"],
        vec!["rev-list", "--format=%x1e%(trailers:key=Coop-Task,valueonly,separator=%x1f)", "v1.0.0", "--"],
        vec!["for-each-ref", "--format=%(refname) %(symref)", "refs/remotes/origin/HEAD", "refs/heads/main"],
        vec!["log", "-g", "--date=unix", "--format=%H%x1f%gd%x1f%gs", "refs/heads/main", "--"],
        vec!["rev-list", "--left-right", "--since=15 days ago", "HEAD~1...HEAD", "--"],
        vec!["rev-parse", "--revs-only", "HEAD", "--tags", "--remotes", "--symbolic-full-name", "HEAD", "--"],
        vec!["rev-parse", "HEAD", "origin/HEAD", "--"],
        vec!["for-each-ref", "--format=%(refname) %(objectname)", "refs/heads/main", "refs/remotes/origin/main"],
        vec!["merge-base", "--is-ancestor", &first, &head],
        vec!["rev-parse", "--revs-only", "@{upstream}", "--symbolic-full-name", "@{upstream}", "--"],
        vec!["log", "-z", "--cherry-pick", "--right-only", "--no-merges", "--pretty=raw", "refs/heads/main...HEAD", "--"],
        vec!["status", "--porcelain"],
        vec!["config", "--get", "remote.origin.url"],
        vec!["diff", "--no-color", "--no-ext-diff", "--no-textconv", &first, "HEAD", "--"],
    ];
    for args in &reads {
        assert!(read(&path, args).is_some(), "the app could not read with {args:?}");
    }
    let (_, diff) = crate::live::commit_show(&path, &head);
    assert!(diff.contains("+mine"), "{diff}");
    assert!(crate::live::round_diff(&path, &first, "none").is_none());
    let mut log = reader(&path, &["log", "-p", "--no-color", "--no-ext-diff", "--no-textconv", &head, "--"]).unwrap();
    let mut log = log.stdout(Stdio::piped()).stderr(Stdio::null()).spawn().unwrap();
    let ids = reader(&path, &["patch-id", "--stable"]).unwrap().stdin(log.stdout.take().unwrap()).output().unwrap();
    let _ = log.wait();
    assert!(!ids.stdout.is_empty());
    // A worktree's status, through its own pointer to the repository.
    assert!(read(&s.dir.join("wt").to_string_lossy(), &["status", "--porcelain"]).is_some_and(|s| s.contains("a.txt")));
    // The person's console: a pager would run on a terminal.
    assert_eq!(s.take(), BTreeSet::new(), "a reader ran a program the repository names");

    // Removing a worktree that holds a change is refused, and git's own check would run a filter.
    let wt = s.dir.join("wt").to_string_lossy().into_owned();
    let out = crate::live::output_for(&path, &["git".into(), "worktree".into(), "remove".into(), wt.clone()]).unwrap();
    assert!(!out.status.success() && String::from_utf8_lossy(&out.stderr).contains("contains modified or untracked files"));
    assert!(s.dir.join("wt").exists());

    // Fetch, Pull and Push, as the push menu runs them, and a rebase that replays a commit.
    assert_eq!(crate::live::fetch_or_pull(&path, "work", false), Ok("Checked the remote.".to_string()));
    s.ok(&work, &["checkout", "-q", "--", "a.txt"]);
    assert_eq!(crate::live::pull_rebase(&path), Ok(None));
    assert_eq!(s.ok(&work, &["log", "-2", "--format=%s"]), "Mine\nSecond");
    assert_eq!(s.ok(&work, &["log", "-1", "--format=%cn"]), "Pat Doe", "the person's identity signs the rebased commit");
    let push = crate::live::output_for(&path, &["git".into(), "push".into(), "-q".into()]).unwrap();
    assert!(push.status.success(), "{}", String::from_utf8_lossy(&push.stderr));
    assert_eq!(in_console(&work, &["git", "push"]), Some(0));
    // A new branch, published as Push publishes one, then set to follow the remote.
    s.ok(&work, &["branch", "fresh"]);
    let argv = ["git", "push", "-q", "origin", "refs/heads/fresh:refs/heads/fresh"].map(String::from);
    let publish = crate::live::output_for(&path, &argv).unwrap();
    assert!(publish.status.success(), "{}", String::from_utf8_lossy(&publish.stderr));
    set_upstream(&path, "fresh", "origin").unwrap();
    assert_eq!(s.ok(&work, &["rev-parse", "--abbrev-ref", "fresh@{upstream}"]), "origin/fresh");
    s.ok(&other, &["pull", "-q", "--rebase", "origin", "main"]);
    std::fs::write(other.join("d.txt"), "later\n").unwrap();
    s.ok(&other, &["add", "d.txt"]);
    s.ok(&other, &["commit", "-q", "-m", "Later"]);
    s.ok(&other, &["push", "-q", "origin", "HEAD:main"]);
    assert_eq!(crate::live::fetch_or_pull(&path, "work", true), Ok("Got the latest.".to_string()));

    // A rebase that stops on a conflict, under a merge driver, is undone.
    std::fs::write(other.join("a.txt"), "theirs\n").unwrap();
    s.ok(&other, &["commit", "-q", "-am", "Theirs"]);
    s.ok(&other, &["push", "-q", "origin", "HEAD:main"]);
    std::fs::write(work.join("a.txt"), "ours\n").unwrap();
    s.ok(&work, &["commit", "-q", "-am", "Ours"]);
    let before = s.ok(&work, &["rev-parse", "HEAD"]);
    let (_, all) = crate::live::pull_rebase(&path).unwrap_err();
    assert!(all.contains("was undone"), "{all}");
    assert_eq!(s.ok(&work, &["rev-parse", "HEAD"]), before);
    assert_eq!(s.ok(&work, &["symbolic-ref", "HEAD"]), "refs/heads/main");
    assert_eq!(s.ok(&work, &["status", "--porcelain"]), "");
    assert!(!work.join(".git/rebase-merge").exists() && !work.join(".git/rebase-apply").exists());

    // The branch menu: a new branch, a switch back, and a delete. A hook or a filter of the
    // repository would run on each checkout under plain git.
    let run = |op: BranchOp| {
        let mut run = branch_op(&path, &op).unwrap();
        let out = run.command.output().unwrap();
        (out.status.success(), String::from_utf8_lossy(&out.stderr).into_owned())
    };
    assert!(branches(&path).is_some_and(|b| b.contains(&"main".to_string()) && b.contains(&"fresh".to_string())));
    assert_eq!(run(BranchOp::Create("topic".into())).0, true);
    assert_eq!(s.ok(&work, &["symbolic-ref", "HEAD"]), "refs/heads/topic");
    assert_eq!(run(BranchOp::Create("topic".into())).0, false, "a name in use is refused");
    std::fs::write(work.join("e.txt"), "topic\n").unwrap();
    s.ok(&work, &["add", "e.txt"]);
    s.ok(&work, &["commit", "-q", "-m", "Topic"]);
    assert_eq!(only_on(&path, "topic"), Some(1));
    assert_eq!(only_on(&path, "fresh"), Some(0));
    assert_eq!(run(BranchOp::Switch("main".into())).0, true);
    assert_eq!(s.ok(&work, &["symbolic-ref", "HEAD"]), "refs/heads/main");
    assert!(!work.join("e.txt").exists(), "the switch took the other branch's file out");
    assert_eq!(s.ok(&work, &["status", "--porcelain"]), "");
    // Never forced: a branch with commits nothing else holds stays.
    let (deleted, why) = run(BranchOp::Delete("topic".into()));
    assert!(!deleted && why.contains("not fully merged"), "{why}");
    assert_eq!(run(BranchOp::Delete("fresh".into())).0, true);
    assert!(branches(&path).is_some_and(|b| !b.contains(&"fresh".to_string()) && b.contains(&"topic".to_string())));
    // A change the switch would overwrite refuses it, and the checkout stays as it was.
    std::fs::write(work.join("a.txt"), "edited\n").unwrap();
    s.ok(&work, &["branch", "-f", "topic", "HEAD~1"]);
    let (switched, why) = run(BranchOp::Switch("topic".into()));
    assert!(!switched && why.contains("would be overwritten"), "{why}");
    assert_eq!(s.ok(&work, &["symbolic-ref", "HEAD"]), "refs/heads/main");
    s.ok(&work, &["checkout", "-q", "--", "a.txt"]);
    // The branch another worktree has checked out is neither switched to nor deleted.
    let elsewhere = s.ok(&s.dir.join("wt"), &["symbolic-ref", "--short", "HEAD"]);
    for op in [BranchOp::Switch(elsewhere.clone()), BranchOp::Delete(elsewhere.clone())] {
        assert!(branch_op(&path, &op).is_err_and(|e| e.to_string() == BRANCH_IN_WORKTREE), "{op:?}");
    }
    // A branch a box added to packed-refs under a name that differs only in case: on a file
    // system that folds case its delete would remove the other branch's file.
    let tip = s.ok(&work, &["rev-parse", "HEAD"]);
    s.ok(&work, &["pack-refs", "--all"]);
    let packed = work.join(".git/packed-refs");
    let mut refs = std::fs::read_to_string(&packed).unwrap();
    refs.push_str(&format!("{tip} refs/heads/Main\n"));
    std::fs::write(&packed, refs).unwrap();
    for op in [BranchOp::Delete("Main".into()), BranchOp::Switch("Main".into()), BranchOp::Create("MAIN".into())] {
        assert!(branch_op(&path, &op).is_err_and(|e| e.to_string() == BRANCH_TWIN), "{op:?}");
    }
    std::fs::write(&packed, std::fs::read_to_string(&packed).unwrap().replace(&format!("{tip} refs/heads/Main\n"), "")).unwrap();
    assert!(same_file_name("caf\u{e9}", "cafe\u{301}") && same_file_name("Topic", "topic"));
    assert!(!same_file_name("topic", "topic2") && !same_file_name("caf\u{e9}", "cafe") && !same_file_name("caf\u{e9}", "th\u{e9}"));
    // No branch command while a merge is not finished: the view holds no MERGE_HEAD for git to see.
    std::fs::write(work.join(".git/MERGE_HEAD"), format!("{tip}\n")).unwrap();
    for op in [BranchOp::Switch("topic".into()), BranchOp::Create("other".into()), BranchOp::Delete("topic".into())] {
        assert!(branch_op(&path, &op).is_err_and(|e| e.to_string() == BRANCH_MID_OPERATION), "{op:?}");
    }
    std::fs::remove_file(work.join(".git/MERGE_HEAD")).unwrap();
    // A branch another worktree is rebasing is in use, though that worktree's HEAD is detached.
    let wt_git = work.join(".git/worktrees/wt");
    std::fs::create_dir(wt_git.join("rebase-merge")).unwrap();
    std::fs::write(wt_git.join("rebase-merge/head-name"), "refs/heads/topic\n").unwrap();
    assert!(branch_op(&path, &BranchOp::Delete("topic".into())).is_err_and(|e| e.to_string() == BRANCH_IN_WORKTREE));
    std::fs::remove_dir_all(wt_git.join("rebase-merge")).unwrap();
    // A deleted branch leaves no reflog that would stop a branch named under it.
    s.ok(&work, &["branch", "gone"]);
    assert!(work.join(".git/logs/refs/heads/gone").is_file());
    assert_eq!(run(BranchOp::Delete("gone".into())).0, true);
    forget_reflog(&path, "gone");
    assert!(!work.join(".git/logs/refs/heads/gone").exists());
    s.ok(&work, &["branch", "gone/sub"]);
    s.ok(&work, &["branch", "-D", "gone/sub"]);
    // A name that is an option, or one git would read as something else, never reaches git.
    for odd in ["-D", "--force", "a b", "a..b", "@", "x.lock", "a:b", ""] {
        assert!(branch_op(&path, &BranchOp::Switch(odd.into())).is_err(), "{odd}");
        assert!(branch_op(&path, &BranchOp::Create(odd.into())).is_err(), "{odd}");
        assert!(branch_op(&path, &BranchOp::Delete(odd.into())).is_err(), "{odd}");
    }
    s.ok(&work, &["branch", "-D", "topic"]);
    assert_eq!(s.take(), BTreeSet::new(), "a branch switch, create or delete ran a program the repository names");

    // Remotes whose transport runs a program: ssh, a git:// proxy, and a password over https.
    let port = asks_for_a_password();
    for url in ["ssh://127.0.0.1:1/x.git".to_string(), "git://127.0.0.1:1/x.git".into(), format!("http://127.0.0.1:{port}/x.git")] {
        s.ok(&work, &["remote", "set-url", "origin", &url]);
        let (why, _) = crate::live::fetch_or_pull(&path, "work", false).unwrap_err();
        assert!(why.contains("co:op does not use core.sshcommand, "), "{url}: {why}");
    }
    s.ok(&work, &["remote", "set-url", "origin", &origin.to_string_lossy()]);
    assert_eq!(s.take(), BTreeSet::new(), "a Fetch, Pull or Push ran a program the repository names");

    // The person's own credential helper still runs, and one their global config includes for
    // the repository's folder.
    let include = s.dir.join("work.gitconfig");
    std::fs::write(&include, format!("[credential]\n\thelper = {}\n", s.program("person-credential"))).unwrap();
    let mut global = std::fs::read_to_string(&person).unwrap();
    global.push_str(&format!("[includeIf \"gitdir:{}/\"]\n\tpath = {}\n", work.display(), include.display()));
    std::fs::write(&person, global).unwrap();
    s.ok(&work, &["remote", "set-url", "origin", &format!("http://127.0.0.1:{port}/x.git")]);
    assert!(crate::live::fetch_or_pull(&path, "work", false).is_err());
    assert_eq!(s.take(), BTreeSet::from(["person-credential".to_string()]));
    PERSON.with(|p| *p.borrow_mut() = None);

    // Plain git runs every plant: each of them could have fired.
    let plain = |args: &[&str]| _ = s.plain(&work, args);
    let url = |to: &str| _ = s.ok(&work, &["remote", "set-url", "origin", to]);
    url(&origin.to_string_lossy());
    std::fs::write(work.join("a.txt"), "changed\n").unwrap();
    plain(&["status"]);
    s.ok(&work, &["checkout", "-q", "--", "a.txt"]);
    plain(&["log", "-p", "-1"]);
    plain(&["diff", "HEAD~1", "HEAD"]);
    plain(&["pull", "--rebase"]);
    plain(&["rebase", "--abort"]);
    plain(&["commit", "--allow-empty", "-m", "Signed"]);
    plain(&["-c", "commit.gpgsign=false", "commit", "--allow-empty"]);
    plain(&["-c", "commit.gpgsign=false", "commit", "--allow-empty", "-m", "Unsigned"]);
    plain(&["-c", "commit.gpgsign=false", "commit", "--amend", "--allow-empty", "-m", "Amended"]);
    plain(&["checkout", "-q", "-B", "behind", "origin/main~1"]);
    plain(&["merge", "--ff-only", "origin/main"]);
    plain(&["push", "origin", "HEAD:refs/heads/x"]);
    plain(&["fetch"]);
    url("ssh://127.0.0.1:1/x.git");
    plain(&["fetch"]);
    url("git://127.0.0.1:1/x.git");
    plain(&["fetch"]);
    url(&format!("http://127.0.0.1:{port}/x.git"));
    plain(&["fetch"]);
    let _ = Command::new("/usr/bin/script")
        .args(["-q", "/dev/null"])
        .arg(git())
        .args(["log", "-1"])
        .current_dir(&work)
        .env("GIT_CONFIG_NOSYSTEM", "1")
        .env("GIT_CONFIG_GLOBAL", "/dev/null")
        .env_remove("GIT_PAGER")
        .stdin(Stdio::null())
        .output();
    let mut all: BTreeSet<String> = PROGRAMS.iter().map(|(p, _)| p.to_string()).filter(|p| p != "person-credential").collect();
    all.extend(HOOKS.iter().map(|h| format!("hook-{h}")));
    let ran = s.take();
    assert_eq!(all.difference(&ran).collect::<Vec<_>>(), Vec::<&String>::new(), "a plant plain git never ran");
}

/// A submodule has a git dir and config of its own, and the in-tree `.gitmodules` can ask that
/// status looks into it and fetch goes into it. The app's git never enters it.
#[test]
fn no_app_git_enters_a_submodule() {
    let s = Scratch::new("submodule");
    let (lib, work) = (s.dir.join("lib"), s.dir.join("work"));
    for dir in [&lib, &work] {
        std::fs::create_dir_all(dir).unwrap();
        s.ok(dir, &["init", "-q"]);
    }
    std::fs::write(lib.join("a.txt"), "a\n").unwrap();
    s.ok(&lib, &["add", "a.txt"]);
    s.ok(&lib, &["commit", "-q", "-m", "Lib"]);
    s.ok(&work, &["-c", "protocol.file.allow=always", "submodule", "add", "-q", &lib.to_string_lossy(), "sub"]);
    s.ok(&work, &["config", "-f", ".gitmodules", "submodule.sub.ignore", "none"]);
    s.ok(&work, &["config", "-f", ".gitmodules", "submodule.sub.fetchRecurseSubmodules", "true"]);
    s.ok(&work, &["commit", "-q", "-am", "Work"]);
    let sub = work.join("sub");
    s.plant(&sub);
    s.ok(&sub, &["config", "protocol.file.allow", "always"]);
    // A change of the same size: only a clean filter can tell it from the commit.
    std::fs::write(sub.join("a.txt"), "b\n").unwrap();
    s.take();
    let path = work.to_string_lossy().into_owned();
    assert!(read(&path, &["status", "--porcelain"]).is_some());
    assert!(read(&path, &["diff", "--stat"]).is_some());
    s.ok(&work, &["remote", "add", "origin", &work.to_string_lossy()]);
    person_over_ssh("submodule", "");
    assert!(crate::live::fetch_or_pull(&path, "work", false).is_ok());
    // The submodule as a project of its own: read under its own view, with none of its programs.
    assert!(read(&sub.to_string_lossy(), &["status", "--porcelain"]).is_some_and(|s| s.contains("a.txt")));
    assert!(read(&sub.to_string_lossy(), &["diff", "--stat"]).is_some());
    assert_eq!(s.take(), BTreeSet::new(), "the app's git ran a program the submodule names");
    s.plain(&work, &["status", "--porcelain"]);
    s.plain(&work, &["-c", "protocol.file.allow=always", "fetch"]);
    let ran = s.take();
    assert!(ran.contains("filter") && ran.contains("uploadpack"), "plain git did not enter the submodule: {ran:?}");
}

/// A partial clone fetches an object it lacks when a command reads it, through whatever
/// `remote.<name>.uploadpack` its config names. A reader never fetches.
#[test]
fn a_reader_never_fetches_a_missing_object() {
    let s = Scratch::new("lazy");
    let server = s.dir.join("server");
    std::fs::create_dir_all(&server).unwrap();
    s.ok(&server, &["init", "-q"]);
    std::fs::write(server.join("a.txt"), "one\n").unwrap();
    s.ok(&server, &["add", "a.txt"]);
    s.ok(&server, &["commit", "-q", "-m", "First"]);
    s.ok(&server, &["config", "uploadpack.allowFilter", "true"]);
    let url = format!("file://{}", server.display());
    s.ok(&s.dir, &["clone", "-q", "--no-checkout", "--filter=blob:none", &url, "client"]);
    let client = s.dir.join("client");
    s.ok(&client, &["config", "remote.origin.uploadpack", &s.program("uploadpack")]);
    s.take();
    let path = client.to_string_lossy().into_owned();
    assert!(read(&path, &["show", "HEAD:a.txt"]).is_none());
    let (body, _) = crate::live::commit_show(&path, "HEAD");
    assert!(body.contains("The project is a partial clone"), "{body}");
    assert_eq!(s.take(), BTreeSet::new(), "a reader fetched through the repository's upload-pack");
    assert!(s.plain(&client, &["show", "HEAD:a.txt"]).status.success());
    assert_eq!(s.take(), BTreeSet::from(["uploadpack".to_string()]), "plain git fetches the missing object");
}

/// The console's Fetch the full history ends a shallow clone in the real repository, not only in
/// the view git ran under; a worktree with no changes is removed.
#[test]
fn a_command_finishes_its_work_in_the_real_repository() {
    let s = Scratch::new("finish");
    let server = s.dir.join("server");
    std::fs::create_dir_all(&server).unwrap();
    s.ok(&server, &["init", "-q"]);
    for n in 1..=3 {
        s.ok(&server, &["commit", "-q", "--allow-empty", "-m", &format!("Change {n}")]);
    }
    s.ok(&s.dir, &["clone", "-q", "--depth=1", &format!("file://{}", server.display()), "work"]);
    person_over_ssh("finish", "");
    let work = s.dir.join("work");
    assert!(work.join(".git/shallow").exists());
    assert_eq!(in_console(&work, &["git", "fetch", "--unshallow"]), Some(0));
    assert!(!work.join(".git/shallow").exists(), "the clone is still shallow");
    assert_eq!(s.ok(&work, &["rev-list", "--count", "HEAD"]), "3");

    s.ok(&work, &["worktree", "add", "-q", "../wt"]);
    let path = work.to_string_lossy().into_owned();
    let wt = s.dir.join("wt").to_string_lossy().into_owned();
    let out = crate::live::output_for(&path, &["git".into(), "worktree".into(), "remove".into(), wt]).unwrap();
    assert!(out.status.success(), "{}", String::from_utf8_lossy(&out.stderr));
    assert!(!s.dir.join("wt").exists());
    assert_eq!(s.ok(&work, &["worktree", "list", "--porcelain"]).matches("worktree ").count(), 1);
}

/// A `.git` file that points into another repository is refused: its git dir does not name this
/// folder back.
#[test]
fn a_git_pointer_into_another_repository_is_refused() {
    let s = Scratch::new("pointer");
    let (victim, box_dir) = (s.dir.join("victim"), s.dir.join("box"));
    std::fs::create_dir_all(&victim).unwrap();
    s.ok(&victim, &["init", "-q"]);
    s.ok(&victim, &["commit", "-q", "--allow-empty", "-m", "Secret"]);
    s.ok(&victim, &["worktree", "add", "-q", "../linked"]);
    std::fs::create_dir_all(&box_dir).unwrap();
    std::fs::write(box_dir.join(".git"), format!("gitdir: {}\n", victim.join(".git/worktrees/linked").display())).unwrap();
    let secret = |dir: &Path| read(&dir.to_string_lossy(), &["log", "-1", "--format=%s"]).is_some_and(|s| s.trim() == "Secret");
    assert!(!secret(&box_dir));
    assert!(secret(&s.dir.join("linked")));
    // A `.git` link: to another repository's own `.git`, or to a worktree's git dir that names
    // another folder, it is refused; to the worktree's git dir that names this folder, it is read.
    std::fs::remove_file(box_dir.join(".git")).unwrap();
    std::os::unix::fs::symlink(victim.join(".git"), box_dir.join(".git")).unwrap();
    assert!(!secret(&box_dir));
    std::fs::remove_file(box_dir.join(".git")).unwrap();
    std::os::unix::fs::symlink(victim.join(".git/worktrees/linked"), box_dir.join(".git")).unwrap();
    assert!(!secret(&box_dir));
    let linked = s.dir.join("linked");
    std::fs::remove_file(linked.join(".git")).unwrap();
    std::os::unix::fs::symlink(victim.join(".git/worktrees/linked"), linked.join(".git")).unwrap();
    assert!(secret(&linked));
    // A backlink relative to the worktree's git dir, as git 2.48's worktree.useRelativePaths writes.
    std::fs::write(victim.join(".git/worktrees/linked/gitdir"), "../../../../linked/.git\n").unwrap();
    assert!(secret(&linked));
    // `git init --separate-git-dir` leaves a pointer nothing names back.
    let separate = s.dir.join("separate");
    s.ok(&s.dir, &["init", "-q", "--separate-git-dir", &s.dir.join("elsewhere.git").to_string_lossy(), "separate"]);
    s.ok(&separate, &["commit", "-q", "--allow-empty", "-m", "Secret"]);
    assert!(!secret(&separate));
}

/// Moves `name` out of the git dir `g` into `outside` and leaves a link to it in its place.
fn link_out(g: &Path, name: &str, outside: &Path) {
    let to = outside.join(name.replace('/', "-"));
    std::fs::rename(g.join(name), &to).unwrap();
    std::os::unix::fs::symlink(&to, g.join(name)).unwrap();
}

/// Every file under `dir` with its bytes.
fn snapshot(dir: &Path) -> Vec<(PathBuf, Vec<u8>)> {
    let mut files = Vec::new();
    let mut todo = vec![dir.to_path_buf()];
    while let Some(at) = todo.pop() {
        for entry in std::fs::read_dir(&at).unwrap().flatten() {
            if entry.file_type().unwrap().is_dir() {
                todo.push(entry.path());
            } else {
                files.push((entry.path(), std::fs::read(entry.path()).unwrap()));
            }
        }
    }
    files.sort();
    files
}

/// A repository whose object or ref store links elsewhere is refused: through the link, git would
/// read another repository's objects, or write the app's ref updates into the file it names.
#[test]
fn a_link_in_the_store_is_refused() {
    let s = Scratch::new("store");
    let stores = [
        "objects/pack",
        "objects/info",
        "refs",
        "refs/heads/main",
        "packed-refs",
        "shallow",
        "index",
        "logs",
        "logs/HEAD",
        "logs/refs/heads/main",
        "HEAD",
    ];
    for (n, name) in stores.iter().enumerate() {
        let (work, outside) = (s.dir.join(format!("r{n}")), s.dir.join(format!("outside{n}")));
        std::fs::create_dir_all(&work).unwrap();
        std::fs::create_dir_all(&outside).unwrap();
        s.ok(&work, &["init", "-q"]);
        std::fs::write(work.join("a.txt"), "a\n").unwrap();
        s.ok(&work, &["add", "a.txt"]);
        s.ok(&work, &["commit", "-q", "-m", "First"]);
        s.ok(&work, &["gc", "-q"]);
        s.ok(&work, &["commit", "-q", "--allow-empty", "-m", "Second"]);
        let path = work.to_string_lossy().into_owned();
        assert!(read(&path, &["log", "-1"]).is_some(), "{name}: the repository is read before the link");
        let g = work.join(".git");
        if !g.join(name).exists() {
            std::fs::write(g.join(name), "").unwrap();
        }
        if *name == "HEAD" {
            // A HEAD that links out of refs/.
            std::fs::write(outside.join("HEAD"), "ref: refs/heads/main\n").unwrap();
            std::fs::remove_file(g.join("HEAD")).unwrap();
            std::os::unix::fs::symlink(outside.join("HEAD"), g.join("HEAD")).unwrap();
        } else {
            link_out(&g, name, &outside);
        }
        let before = snapshot(&outside);
        assert!(read(&path, &["log", "-1"]).is_none(), "{name}: a link in the store was followed");
        let out = crate::live::output_for(&path, &["git".into(), "fetch".into(), path.clone()]).unwrap();
        assert!(!out.status.success(), "{name}: a fetch ran through a link in the store");
        assert_eq!(snapshot(&outside), before, "{name}: the file the link names changed");
    }
    // HEAD may be the link into refs/ that old git wrote.
    let work = s.dir.join("old-head");
    std::fs::create_dir_all(&work).unwrap();
    s.ok(&work, &["init", "-q"]);
    s.ok(&work, &["commit", "-q", "--allow-empty", "-m", "First"]);
    std::fs::remove_file(work.join(".git/HEAD")).unwrap();
    std::os::unix::fs::symlink("refs/heads/main", work.join(".git/HEAD")).unwrap();
    assert!(read(&work.to_string_lossy(), &["log", "-1"]).is_some());
}

/// A remote that is a folder on this Mac runs git there: a push runs that repository's hooks, which
/// a box can write. The app reaches a remote only over the network, however the repository names
/// the folder. Its commands write no reflog line through the real `logs/`.
#[test]
fn a_command_reaches_no_remote_on_this_mac() {
    let s = Scratch::new("local");
    let (work, origin) = (s.dir.join("work"), s.dir.join("origin.git"));
    s.ok(&s.dir, &["init", "-q", "--bare", "origin.git"]);
    s.ok(&s.dir, &["clone", "-q", "origin.git", "work"]);
    s.ok(&work, &["commit", "-q", "--allow-empty", "-m", "First"]);
    s.ok(&work, &["push", "-q", "-u", "origin", "HEAD:main"]);
    write_program(&origin.join("hooks/pre-receive"), &format!("touch '{}'", s.marks.join("hook-pre-receive").display()));
    s.ok(&work, &["commit", "-q", "--allow-empty", "-m", "Second"]);
    let path = work.to_string_lossy().into_owned();
    let push = || crate::live::output_for(&path, &["git".into(), "push".into(), "-q".into()]).unwrap();
    let url = |to: &str| _ = s.ok(&work, &["remote", "set-url", "origin", to]);
    let local = origin.to_string_lossy().into_owned();
    for to in [local.clone(), format!("file://{local}"), format!("nowhere::{local}")] {
        url(&to);
        let out = push();
        assert!(!out.status.success() && String::from_utf8_lossy(&out.stderr).contains("not allowed"), "{to}");
        let (why, _) = crate::live::fetch_or_pull(&path, "work", false).unwrap_err();
        assert!(why.contains(crate::git::LOCAL_REMOTE), "{to}: {why}");
    }
    // Named through a rewrite, or as the push default.
    url("nowhere:origin.git");
    s.ok(&work, &["config", &format!("url.{}/.insteadOf", s.dir.display()), "nowhere:"]);
    assert!(!push().status.success());
    s.ok(&work, &["remote", "add", "fork", &local]);
    s.ok(&work, &["config", "remote.pushDefault", "fork"]);
    assert!(!push().status.success());
    assert_eq!(s.take(), BTreeSet::new(), "a push ran the remote folder's hook");
    s.ok(&work, &["config", "--unset", "remote.pushDefault"]);
    url(&local);
    assert!(s.plain(&work, &["push", "-q"]).status.success());
    assert_eq!(s.take(), BTreeSet::from(["hook-pre-receive".to_string()]), "plain git runs the remote folder's hook");

    // Over ssh, a pull moves HEAD and a remote branch, and the real reflogs stay as they were.
    person_over_ssh("local", "");
    std::fs::remove_file(origin.join("hooks/pre-receive")).unwrap();
    let other = s.dir.join("other");
    s.ok(&s.dir, &["clone", "-q", "origin.git", "other"]);
    s.ok(&other, &["commit", "-q", "--allow-empty", "-m", "Third"]);
    s.ok(&other, &["push", "-q", "origin", "HEAD:main"]);
    s.ok(&work, &["reset", "-q", "--hard", "origin/main~1"]);
    let logs = snapshot(&work.join(".git/logs"));
    assert_eq!(crate::live::fetch_or_pull(&path, "work", true), Ok("Got the latest.".to_string()));
    assert_eq!(s.ok(&work, &["rev-parse", "HEAD"]), s.ok(&other, &["rev-parse", "HEAD"]));
    assert_eq!(snapshot(&work.join(".git/logs")), logs, "a command wrote the real reflogs");
}

/// A repository that borrows another's objects would tell a remote that repository's branch tips,
/// and could push its objects: its Fetch, Pull and Push are refused. Its history is still read.
#[test]
fn a_repository_that_borrows_objects_is_not_fetched_or_pushed() {
    let s = Scratch::new("alternates");
    let (other, work) = (s.dir.join("other"), s.dir.join("work"));
    std::fs::create_dir_all(&other).unwrap();
    s.ok(&other, &["init", "-q"]);
    s.ok(&other, &["commit", "-q", "--allow-empty", "-m", "Private"]);
    s.ok(&s.dir, &["init", "-q", "--bare", "origin.git"]);
    s.ok(&s.dir, &["clone", "-q", "origin.git", "work"]);
    s.ok(&work, &["commit", "-q", "--allow-empty", "-m", "First"]);
    person_over_ssh("alternates", "");
    let path = work.to_string_lossy().into_owned();
    assert!(crate::live::fetch_or_pull(&path, "work", false).is_ok());
    std::fs::write(work.join(".git/objects/info/alternates"), format!("{}\n", other.join(".git/objects").display())).unwrap();
    let (why, _) = crate::live::fetch_or_pull(&path, "work", false).unwrap_err();
    assert!(why.contains("borrows objects from"), "{why}");
    assert!(!crate::live::output_for(&path, &["git".into(), "push".into(), "origin".into(), "HEAD:main".into()]).unwrap().status.success());
    assert!(read(&path, &["log", "-1"]).is_some());
    std::fs::remove_file(work.join(".git/objects/info/alternates")).unwrap();
    std::fs::write(work.join(".git/objects/info/http-alternates"), "https://example.invalid/objects\n").unwrap();
    assert!(crate::live::fetch_or_pull(&path, "work", false).is_err());
}

/// A Push of a repository that keeps files in Git LFS sends them first with git-lfs, as its
/// pre-push hook would, and pushes only if that worked; with no git-lfs, it is refused.
#[test]
fn a_push_sends_the_lfs_files_first() {
    let s = Scratch::new("lfs");
    let work = s.dir.join("work");
    person_over_ssh("lfs", "");
    s.ok(&s.dir, &["init", "-q", "--bare", "origin.git"]);
    s.ok(&s.dir, &["clone", "-q", "origin.git", "work"]);
    std::fs::write(work.join(".gitattributes"), "*.bin filter=lfs diff=lfs merge=lfs -text\n").unwrap();
    s.ok(&work, &["add", ".gitattributes"]);
    s.ok(&work, &["commit", "-q", "-m", "First"]);
    s.ok(&work, &["push", "-q", "-u", "origin", "HEAD:main"]);
    std::fs::create_dir_all(work.join(".git/lfs/objects")).unwrap();
    let path = work.to_string_lossy().into_owned();
    let push = || crate::live::output_for(&path, &["git".into(), "push".into(), "-q".into()]).unwrap();
    let pushed = || s.ok(&s.dir.join("origin.git"), &["rev-parse", "main"]) == s.ok(&work, &["rev-parse", "HEAD"]);
    // The LFS store is a link in the view, never a copy.
    let view = reader_view(&locate(&work, true).unwrap()).unwrap();
    assert!(std::fs::symlink_metadata(view.join("lfs")).unwrap().file_type().is_symlink());

    s.ok(&work, &["commit", "-q", "--allow-empty", "-m", "Second"]);
    let out = push();
    assert!(!out.status.success() && String::from_utf8_lossy(&out.stderr).contains("git-lfs is not installed"));
    assert!(!pushed());

    let (lfs, args) = (s.bin.join("git-lfs"), s.dir.join("lfs-args"));
    LFS.with(|p| *p.borrow_mut() = Some(lfs.clone()));
    write_program(&lfs, &format!("echo \"$@\" > '{}'\nexit 1", args.display()));
    assert!(!push().status.success());
    assert_eq!(std::fs::read_to_string(&args).unwrap(), "push origin HEAD\n");
    assert!(!pushed(), "the push ran after git-lfs failed");

    write_program(&lfs, &format!("echo \"$@\" > '{}'", args.display()));
    std::fs::remove_file(&args).unwrap();
    let out = push();
    assert!(out.status.success(), "{}", String::from_utf8_lossy(&out.stderr));
    assert_eq!(std::fs::read_to_string(&args).unwrap(), "push origin HEAD\n");
    assert!(pushed());
    LFS.with(|p| *p.borrow_mut() = None);
}

/// The settings that only say where and how a checkout works reach git: a sparse checkout stays
/// sparse through a Pull, `remote.pushDefault` picks where a Push goes, and `url.<base>.insteadOf`
/// rewrites a remote's url. What git leaves in the git dir for the person reaches the real one.
#[test]
fn the_checkout_s_own_layout_and_remotes_hold() {
    let s = Scratch::new("layout");
    let (work, other) = (s.dir.join("work"), s.dir.join("other"));
    person_over_ssh("layout", "");
    s.ok(&s.dir, &["init", "-q", "--bare", "origin.git"]);
    s.ok(&s.dir, &["init", "-q", "--bare", "fork.git"]);
    s.ok(&s.dir, &["clone", "-q", "origin.git", "other"]);
    for f in ["a/x", "b/y"] {
        std::fs::create_dir_all(other.join(f).parent().unwrap()).unwrap();
        std::fs::write(other.join(f), "x\n").unwrap();
    }
    s.ok(&other, &["add", "."]);
    s.ok(&other, &["commit", "-q", "-m", "First"]);
    s.ok(&other, &["push", "-q", "origin", "HEAD:main"]);
    s.ok(&s.dir, &["clone", "-q", "origin.git", "work"]);
    s.ok(&work, &["sparse-checkout", "set", "--no-cone", "/a/"]);
    assert!(!work.join("b").exists());
    for f in ["a/w", "b/z"] {
        std::fs::write(other.join(f), "w\n").unwrap();
    }
    s.ok(&other, &["add", "."]);
    s.ok(&other, &["commit", "-q", "-m", "Second"]);
    s.ok(&other, &["push", "-q", "origin", "HEAD:main"]);
    // A repository with no reflogs still pulls.
    std::fs::remove_dir_all(work.join(".git/logs")).unwrap();
    let _ = std::fs::remove_file(work.join(".git/FETCH_HEAD"));
    let path = work.to_string_lossy().into_owned();
    assert_eq!(crate::live::fetch_or_pull(&path, "work", true), Ok("Got the latest.".to_string()));
    assert!(work.join("a/w").exists() && !work.join("b").exists(), "the pull filled in the sparse checkout");
    assert_eq!(s.ok(&work, &["rev-parse", "HEAD"]), s.ok(&other, &["rev-parse", "HEAD"]));
    assert!(work.join(".git/FETCH_HEAD").is_file() && work.join(".git/ORIG_HEAD").is_file());
    assert_eq!(s.ok(&work, &["status", "--porcelain"]), "");

    s.ok(&work, &["remote", "add", "fork", &s.dir.join("fork.git").to_string_lossy()]);
    s.ok(&work, &["config", "remote.pushDefault", "fork"]);
    s.ok(&work, &["commit", "-q", "--allow-empty", "-m", "Mine"]);
    let out = crate::live::output_for(&path, &["git".into(), "push".into(), "-q".into()]).unwrap();
    assert!(out.status.success(), "{}", String::from_utf8_lossy(&out.stderr));
    let head = s.ok(&work, &["rev-parse", "HEAD"]);
    assert_eq!(s.ok(&s.dir.join("fork.git"), &["rev-parse", "main"]), head);
    assert_ne!(s.ok(&s.dir.join("origin.git"), &["rev-parse", "main"]), head);

    s.ok(&work, &["remote", "set-url", "origin", "nowhere:origin.git"]);
    s.ok(&work, &["config", &format!("url.ssh://localhost{}/.insteadOf", s.dir.display()), "nowhere:"]);
    assert_eq!(crate::live::fetch_or_pull(&path, "work", false), Ok("Checked the remote.".to_string()));

    // What would write the repository's config in a view, where it is lost, is refused.
    for argv in [&["git", "push", "-u", "origin", "HEAD"][..], &["git", "worktree", "add", "../wt"], &["git", "config", "a.b", "c"]] {
        let argv: Vec<String> = argv.iter().map(|a| a.to_string()).collect();
        assert_eq!(crate::live::output_for(&path, &argv).unwrap().status.code(), Some(128), "{argv:?}");
    }
    assert!(!s.dir.join("wt").exists());
}

#[test]
fn signing_comes_from_the_person_s_global_config_only() {
    use crate::model::Signing;
    let s = Scratch::new("signing");
    let person = s.dir.join("person.gitconfig");
    let with = |config: &str| {
        std::fs::write(&person, config).unwrap();
        PERSON.with(|p| *p.borrow_mut() = Some(person.clone()));
        signing()
    };
    assert_eq!(with("[user]\n\tname = A\n\temail = a@example.com\n"), Signing::Never);
    assert_eq!(with("[commit]\n\tgpgsign = false\n"), Signing::Never);
    assert_eq!(with("[commit]\n\tgpgsign = yes\n"), Signing::Always);
    assert_eq!(with("[user]\n\tsigningkey = ABC\n"), Signing::Key);
    // A file the global config includes counts too, as it does for coop.
    let included = s.dir.join("signing.gitconfig");
    std::fs::write(&included, "[commit]\n\tgpgsign = true\n").unwrap();
    assert_eq!(with(&format!("[include]\n\tpath = {}\n", included.display())), Signing::Always);
    // A repository's own setting, which an agent can write, never turns signing on.
    let repo = s.dir.join("repo");
    assert!(Command::new("git").args(["init", "-q"]).arg(&repo).status().unwrap().success());
    std::fs::write(repo.join(".git/config"), "[commit]\n\tgpgsign = true\n[user]\n\tsigningkey = ABC\n").unwrap();
    assert_eq!(with(""), Signing::Never);
    PERSON.with(|p| *p.borrow_mut() = None);
}

#[test]
fn only_data_settings_reach_the_view() {
    for key in [
        "core.filemode",
        "remote.origin.url",
        "remote.a.b.fetch",
        "branch.main.merge",
        "user.email",
        "extensions.objectformat",
        "core.sparsecheckout",
        "core.sparsecheckoutcone",
        "index.sparse",
        "remote.pushdefault",
        "url.x.insteadof",
        "url.x.pushinsteadof",
    ] {
        assert!(trusted_key(key), "{key}");
    }
    for key in [
        "core.fsmonitor",
        "core.sshcommand",
        "core.hookspath",
        "core.bare",
        "core.worktree",
        "credential.helper",
        "credential.https://x.helper",
        "remote.origin.uploadpack",
        "remote.origin.receivepack",
        "core.gitproxy",
        "filter.lfs.clean",
        "diff.x.textconv",
        "include.path",
        "includeif.gitdir:/x.path",
        "url.x.y",
        "remote.origin.prune",
        "alias.st",
        "extensions.a.b",
    ] {
        assert!(!trusted_key(key), "{key}");
    }
    assert_eq!(entry("remote.Up \"x\".url", Some("a\\b\"c")).unwrap(), "[remote \"Up \\\"x\\\"\"]\n\turl = \"a\\\\b\\\"c\"\n");
    assert_eq!(entry("core.bare", None).unwrap(), "[core]\n\tbare\n");
}

#[test]
fn bounded_commands_drain_large_outputs_and_time_out_with_or_without_stdout() {
    let mut cmd = Command::new("/bin/sh");
    cmd.args(["-c", "printf '%200000s' x"]);
    let output = output_within(cmd, Duration::from_secs(5)).unwrap();
    assert!(output.status.success());
    assert_eq!(output.stdout.len(), 200_000);
    let capped = |script: &str| {
        let mut cmd = Command::new("/bin/sh");
        cmd.args(["-c", script]);
        capped_output(cmd, Duration::from_secs(2), 4)
    };
    assert_eq!(capped("printf 1234").unwrap().stdout, b"1234");
    assert_eq!(capped("printf 12345; exec /bin/sleep 5").unwrap_err().kind(), std::io::ErrorKind::InvalidData);
    for script in ["exec /bin/sleep 5", "exec 1>&-; exec /bin/sleep 5"] {
        let mut cmd = Command::new("/bin/sh");
        cmd.args(["-c", script]);
        let error = output_within(cmd, Duration::from_millis(50)).unwrap_err();
        assert_eq!(error.kind(), std::io::ErrorKind::TimedOut);
    }
}

#[test]
fn checkout_requires_a_local_branch_and_a_resolved_commit() {
    let s = Scratch::new("checkout-head");
    let repo = s.dir.join("repo");
    std::fs::create_dir(&repo).unwrap();
    let dir = repo.to_str().unwrap();
    s.ok(&repo, &["init", "-q", "-b", "topic"]);
    assert!(checkout::inspect(dir).is_err());
    s.ok(&repo, &["commit", "--allow-empty", "-m", "base"]);
    let data = checkout::inspect(dir).unwrap();
    assert_eq!(data.branch, "refs/heads/topic");
    s.ok(&repo, &["checkout", "--detach"]);
    assert!(checkout::inspect(dir).is_err());
}

#[test]
fn discard_cannot_remove_an_unselected_staged_child() {
    let s = Scratch::new("checkout-replaced");
    let repo = s.dir.join("work");
    std::fs::create_dir(&repo).unwrap();
    let dir = repo.to_str().unwrap();
    s.ok(&repo, &["init", "-q"]);
    std::fs::write(repo.join("a"), "base\n").unwrap();
    s.ok(&repo, &["add", "a"]);
    s.ok(&repo, &["-c", "user.name=Pat", "-c", "user.email=pat@example.invalid", "commit", "-m", "base"]);
    s.ok(&repo, &["rm", "a"]);
    std::fs::create_dir(repo.join("a")).unwrap();
    std::fs::write(repo.join("a/b"), "only in index\n").unwrap();
    s.ok(&repo, &["add", "a/b"]);
    std::fs::remove_dir_all(repo.join("a")).unwrap();
    let data = checkout::inspect(dir).unwrap();
    let i = data.files.iter().position(|f| f.path == "a").unwrap();
    assert!(checkout::apply_selection(dir, &data, &[i], None).is_err());
    assert_eq!(s.ok(&repo, &["show", ":a/b"]), "only in index");
    assert!(!repo.join("a").exists());
}

#[test]
fn checkout_fork_changes_leave_the_dirty_project_untouched() {
    let s = Scratch::new("fork-checkout");
    s.signing_key();
    let parent = s.dir.join("parent");
    let workspace = s.dir.join("topic");
    for path in [&parent, &workspace] {
        std::fs::create_dir(path).unwrap();
        s.ok(path, &["init", "-q", "-b", if path == &parent { "main" } else { "topic" }]);
        s.ok(path, &["config", "user.name", "Pat"]);
        s.ok(path, &["config", "user.email", "pat@example.invalid"]);
        s.ok(path, &["commit", "--allow-empty", "-m", "base"]);
        std::fs::write(path.join("one"), "edit").unwrap();
        std::fs::write(path.join("two"), "keep").unwrap();
    }
    let (root, dir) = (parent.to_str().unwrap(), workspace.to_str().unwrap());
    let data = checkout::inspect(dir).unwrap();
    let before = s.ok(&parent, &["rev-parse", "HEAD"]);
    assert!(checkout::ForkWrite::lock(root, "topic", root, false, "edit").is_err());
    checkout::apply_selection(dir, &data, &[0], Some("only one")).unwrap();
    assert_eq!(s.ok(&workspace, &["show", "HEAD:one"]), "edit");
    assert_eq!(checkout::list(dir).unwrap()[0].path, "two");
    assert_eq!(s.ok(&parent, &["rev-parse", "HEAD"]), before);
    assert_eq!(checkout::list(root).unwrap().len(), 2);
}

fn unpushed_repo(s: &Scratch) -> PathBuf {
    let repo = s.dir.join("work");
    s.ok(&s.dir, &["init", "-q", "work"]);
    s.ok(&repo, &["remote", "add", "origin", "https://example.invalid/project"]);
    for text in ["base", "first", "second"] {
        std::fs::write(repo.join("file"), text).unwrap();
        s.ok(&repo, &["add", "file"]);
        s.ok(&repo, &["commit", "-qm", text]);
        if text == "base" {
            s.ok(&repo, &["update-ref", "refs/remotes/origin/main", "HEAD"]);
            s.ok(&repo, &["branch", "--set-upstream-to=origin/main"]);
        }
    }
    repo
}

#[test]
fn uncommit_preserves_index_worktree_and_previous_tip() {
    let s = Scratch::new("uncommit");
    let repo = unpushed_repo(&s);
    let dir = repo.to_str().unwrap();
    std::fs::write(repo.join("other"), "staged").unwrap();
    s.ok(&repo, &["add", "other"]);
    std::fs::write(repo.join("other"), "unstaged").unwrap();
    std::fs::write(repo.join("new"), "untracked").unwrap();
    std::fs::write(repo.join("file"), "more edits").unwrap();
    let index = || std::fs::read(repo.join(".git/index")).unwrap();
    let before = index();
    s.plant(&repo);
    for subject in ["first", "base"] {
        let tip = s.ok(&repo, &["rev-parse", "HEAD"]);
        checkout::uncommit_tip(dir, "main", "origin/main", &tip).unwrap();
        assert_eq!(s.ok(&repo, &["rev-parse", "ORIG_HEAD"]), tip);
        assert_eq!(s.ok(&repo, &["log", "-1", "--format=%s"]), subject);
        assert_eq!(index(), before);
        assert_eq!(s.ok(&repo, &["show", ":file"]), "second");
        assert_eq!(std::fs::read_to_string(repo.join("file")).unwrap(), "more edits");
        assert_eq!(std::fs::read_to_string(repo.join("other")).unwrap(), "unstaged");
        assert_eq!(std::fs::read_to_string(repo.join("new")).unwrap(), "untracked");
        assert!(s.take().is_empty());
    }
}

#[test]
fn uncommit_refuses_stale_busy_or_published_tips() {
    let s = Scratch::new("uncommit-stale");
    let repo = unpushed_repo(&s);
    let dir = repo.to_str().unwrap();
    let tip = s.ok(&repo, &["rev-parse", "HEAD"]);
    let undo = || checkout::uncommit_tip(dir, "main", "origin/main", &tip);
    assert!(checkout::uncommit_tip(dir, "other", "origin/main", &tip).is_err());
    assert!(checkout::uncommit_tip(dir, "main", "origin/other", &tip).is_err());
    assert!(checkout::uncommit_tip(dir, "main", "origin/main", &s.ok(&repo, &["rev-parse", "HEAD^"])).is_err());
    let backup = repo.join(".git/ORIG_HEAD");
    std::fs::write(&backup, "previous").unwrap();
    for name in ["MERGE_HEAD", "index.lock", "ORIG_HEAD.lock", "refs/remotes/origin/main.lock"] {
        let file = repo.join(".git").join(name);
        std::fs::write(&file, &tip).unwrap();
        assert!(undo().is_err());
        assert_eq!(std::fs::read_to_string(&file).unwrap(), tip);
        assert_eq!(std::fs::read_to_string(&backup).unwrap(), "previous");
        assert_eq!(s.ok(&repo, &["rev-parse", "HEAD"]), tip);
        std::fs::remove_file(file).unwrap();
    }
    s.ok(&repo, &["update-ref", "refs/remotes/origin/main", &tip]);
    assert!(undo().unwrap_err().to_string().contains("already on the upstream"));
    assert_eq!(s.ok(&repo, &["rev-parse", "HEAD"]), tip);
    assert!(!repo.join(".git/index.lock").exists());
    assert!(!repo.join(".git/ORIG_HEAD.lock").exists());
}

#[test]
fn uncommit_never_silently_drops_a_side_of_a_merge() {
    let s = Scratch::new("uncommit-merge");
    let repo = unpushed_repo(&s);
    let side = s.ok(&repo, &["commit-tree", "HEAD^{tree}", "-p", "HEAD^", "-m", "side"]);
    let merge = s.ok(&repo, &["commit-tree", "HEAD^{tree}", "-p", "HEAD", "-p", &side, "-m", "merge"]);
    s.ok(&repo, &["update-ref", "HEAD", &merge]);
    let err = checkout::uncommit_tip(repo.to_str().unwrap(), "main", "origin/main", &merge).unwrap_err();
    assert!(err.to_string().contains("merge"));
    assert_eq!(s.ok(&repo, &["rev-parse", "HEAD"]), merge);
}

#[test]
fn local_changes_are_literal_selected_and_checked_again_before_writing() {
    let s = Scratch::new("local-changes");
    let repo = s.dir.join("work");
    std::fs::create_dir(&repo).unwrap();
    let dir = repo.to_str().unwrap();
    s.ok(&repo, &["init", "-q"]);
    s.ok(&repo, &["config", "user.name", "Pat"]);
    s.ok(&repo, &["config", "user.email", "pat@example.invalid"]);
    for path in ["keep", "edit", "delete", "trash"] {
        std::fs::write(repo.join(path), "base\n").unwrap();
    }
    s.ok(&repo, &["add", "."]);
    s.ok(&repo, &["commit", "-m", "base"]);
    std::fs::write(repo.join("keep"), "unrelated\n").unwrap();
    std::fs::write(repo.join("edit"), "stage\n").unwrap();
    s.ok(&repo, &["add", "keep", "edit"]);
    s.ok(&repo, &["rm", "delete"]);
    std::fs::write(repo.join("edit"), "working\n").unwrap();
    std::fs::write(repo.join(":(glob)*"), "literal\n").unwrap();
    std::fs::write(repo.join("trash"), "temporary\n").unwrap();
    let index = |data: &checkout::Snapshot, name: &str| data.files.iter().position(|f| f.path == name).unwrap();
    let data = checkout::inspect(dir).unwrap();
    let edit = index(&data, "edit");
    let patch = checkout::preview(dir, &data.files[edit]).unwrap();
    assert!(patch.contains("+stage") && patch.contains("+working"));
    let batch = checkout::previews(dir, &data.files.iter().rev().collect::<Vec<_>>()).unwrap();
    assert_eq!(batch.len(), 4);
    for file in data.files.iter().filter(|f| f.status != "??") {
        assert_eq!(batch[&file.path], checkout::preview(dir, file).unwrap());
    }
    let key = s.signing_key();
    s.ok(&repo, &["config", "gpg.ssh.program", &s.program("gpg")]);
    s.ok(&repo, &["config", "user.signingkey", "bad-repo-key"]);
    let head = s.ok(&repo, &["rev-parse", "HEAD"]);
    let before = std::fs::read(repo.join(".git/index")).unwrap();
    let commit = || checkout::apply_selection(dir, &data, &[edit, index(&data, "delete")], Some("chosen"));
    let hidden = key.with_extension("hidden");
    std::fs::rename(&key, &hidden).unwrap();
    let error = commit().err().expect("missing signing key must stop the commit");
    assert!(error.to_string().contains("Could not sign"), "{error:#}");
    assert_eq!(s.ok(&repo, &["rev-parse", "HEAD"]), head);
    assert_eq!(std::fs::read(repo.join(".git/index")).unwrap(), before);
    assert!(!repo.join(".git/index.lock").exists());
    assert_eq!(std::fs::read_to_string(repo.join("edit")).unwrap(), "working\n");
    // A signing program that waits for ever, here for a key that is a pipe no one writes, is given up on.
    let pipe = std::ffi::CString::new(key.to_string_lossy().as_bytes()).unwrap();
    // SAFETY: mkfifo reads the path it is given and nothing else.
    assert_eq!(unsafe { libc::mkfifo(pipe.as_ptr(), 0o600) }, 0);
    let asked = std::time::Instant::now();
    let error = commit().err().expect("a signing program that hangs must stop the commit");
    assert!(format!("{error:#}").contains("Git did not finish in "), "{error:#}");
    assert!(asked.elapsed().as_secs() < 45);
    assert_eq!(s.ok(&repo, &["rev-parse", "HEAD"]), head);
    assert!(!repo.join(".git/index.lock").exists());
    // Lets the signing program itself end.
    drop(std::fs::File::options().read(true).write(true).open(&key).unwrap());
    std::fs::remove_file(&key).unwrap();
    std::fs::rename(&hidden, &key).unwrap();
    commit().unwrap();
    assert!(s.take().is_empty());
    let signers = s.dir.join("allowed");
    let public = std::fs::read_to_string(key.with_extension("pub")).unwrap();
    std::fs::write(&signers, format!("pat@example.invalid {public}")).unwrap();
    s.ok(
        &repo,
        &["-c", "gpg.ssh.program=ssh-keygen", "-c", &format!("gpg.ssh.allowedSignersFile={}", signers.display()), "verify-commit", "HEAD"],
    );
    assert_eq!(s.ok(&repo, &["rev-parse", "HEAD^"]), head);
    assert_eq!(s.ok(&repo, &["show", "HEAD:edit"]), "working");
    assert_eq!(s.ok(&repo, &["show", "HEAD:keep"]), "base");
    assert_eq!(s.ok(&repo, &["show", ":keep"]), "unrelated");
    assert_eq!(s.ok(&repo, &["diff", "--name-only", "HEAD^", "HEAD"]), "delete\nedit");
    let data = checkout::inspect(dir).unwrap();
    let trash = index(&data, "trash");
    let new = index(&data, ":(glob)*");
    assert_eq!(checkout::preview(dir, &data.files[new]).unwrap(), "New file\n+literal\n");
    std::fs::write(repo.join(":(glob)*"), "changed\n").unwrap();
    assert!(checkout::preview(dir, &data.files[new]).is_err());
    std::fs::write(repo.join(":(glob)*"), "literal\n").unwrap();
    assert!(checkout::preview(dir, &data.files[trash]).unwrap().contains("-base\n+temporary"));
    let selection = [trash, new];
    std::fs::write(repo.join("trash"), "later\n").unwrap();
    assert!(checkout::preview(dir, &data.files[trash]).is_err());
    assert!(checkout::apply_selection(dir, &data, &selection, None).is_err());
    assert_eq!(std::fs::read_to_string(repo.join("trash")).unwrap(), "later\n");
    assert!(repo.join(":(glob)*").exists());
    let fresh = checkout::inspect(dir).unwrap();
    checkout::apply_selection(dir, &fresh, &selection, None).unwrap();
    assert_eq!(std::fs::read_to_string(repo.join("trash")).unwrap(), "base\n");
    assert!(!repo.join(":(glob)*").exists());
    assert_eq!(s.ok(&repo, &["diff", "--cached", "--name-only"]), "keep");
    let saved = checkout::undo::latest(dir).unwrap();
    std::fs::write(repo.join("trash"), "new work").unwrap();
    assert!(checkout::undo::restore_selection(dir, &saved).is_err());
    assert_eq!(std::fs::read_to_string(repo.join("trash")).unwrap(), "new work");
    std::fs::write(repo.join("trash"), "base\n").unwrap();
    checkout::undo::restore_selection(dir, &saved).unwrap();
    assert_eq!(std::fs::read_to_string(repo.join(":(glob)*")).unwrap(), "literal\n");
    // The fresh review included the later edit, after the stale review was refused.
    assert_eq!(std::fs::read_to_string(repo.join("trash")).unwrap(), "later\n");
    assert!(checkout::undo::restore_selection(dir, &saved).is_err());
    std::fs::write(repo.join("trash"), "stage\n").unwrap();
    s.ok(&repo, &["add", "trash"]);
    std::fs::write(repo.join("trash"), "working\n").unwrap();
    let fresh = checkout::inspect(dir).unwrap();
    checkout::apply_selection(dir, &fresh, &[index(&fresh, "trash")], None).unwrap();
    checkout::undo::restore_selection(dir, &checkout::undo::latest(dir).unwrap()).unwrap();
    assert_eq!(s.ok(&repo, &["show", ":trash"]), "stage");
    assert_eq!(s.ok(&repo, &["show", ":keep"]), "unrelated");
    assert_eq!(std::fs::read_to_string(repo.join("trash")).unwrap(), "working\n");
    std::fs::create_dir(repo.join("nested")).unwrap();
    std::fs::write(repo.join("nested/file"), "before\n").unwrap();
    s.ok(&repo, &["add", "nested/file"]);
    s.ok(&repo, &["commit", "-m", "nested", "--", "nested/file"]);
    s.ok(&repo, &["rm", "nested/file"]);
    let data = checkout::inspect(dir).unwrap();
    checkout::apply_selection(dir, &data, &[index(&data, "nested/file")], None).unwrap();
    assert_eq!(std::fs::read_to_string(repo.join("nested/file")).unwrap(), "before\n");
    checkout::undo::restore_selection(dir, &checkout::undo::latest(dir).unwrap()).unwrap();
    assert!(!repo.join("nested/file").exists());
    let restored = checkout::inspect(dir).unwrap();
    assert_eq!(restored.files[index(&restored, "nested/file")].status, "D ");
}

// Uncommitted changes reads without rename detection: a staged rename is its two literal paths,
// so a commit or a discard acts on the exact names, a leading dash included. A mode-only change
// reads as words, not Git's header lines.
#[test]
fn a_renamed_or_mode_only_local_change_acts_on_its_own_paths() {
    let s = Scratch::new("local-rename");
    s.signing_key();
    let repo = s.dir.join("work");
    std::fs::create_dir(&repo).unwrap();
    let dir = repo.to_str().unwrap();
    s.ok(&repo, &["init", "-q"]);
    s.ok(&repo, &["config", "user.name", "Pat"]);
    s.ok(&repo, &["config", "user.email", "pat@example.invalid"]);
    std::fs::write(repo.join("old name"), "same\n").unwrap();
    write_program(&repo.join("run.sh"), "echo hi");
    std::fs::set_permissions(repo.join("run.sh"), std::os::unix::fs::PermissionsExt::from_mode(0o644)).unwrap();
    s.ok(&repo, &["add", "."]);
    s.ok(&repo, &["commit", "-m", "base"]);
    s.ok(&repo, &["mv", "--", "old name", "-new name"]);
    std::fs::set_permissions(repo.join("run.sh"), std::os::unix::fs::PermissionsExt::from_mode(0o755)).unwrap();
    let index = |data: &checkout::Snapshot, name: &str| data.files.iter().position(|f| f.path == name).unwrap();
    let data = checkout::inspect(dir).unwrap();
    let (old, new, run) = (index(&data, "old name"), index(&data, "-new name"), index(&data, "run.sh"));
    assert_eq!((data.files[old].status.as_str(), data.files[new].status.as_str()), ("D ", "A "));
    let text = checkout::preview(dir, &data.files[run]).unwrap();
    let rows = crate::model::parse_checkout_diff(&text).rows;
    let mode = rows.iter().find(|r| r.text == "Made executable").expect("a note in words");
    assert_eq!(mode.detail.as_deref(), Some("Mode 100644 → 100755"));
    assert!(!rows.iter().any(|r| r.text.starts_with("old mode") || r.text.starts_with("new mode")));
    // Discard the mode change and the rename's new name: the new name leaves, the old stays deleted.
    checkout::apply_selection(dir, &data, &[run, new], None).unwrap();
    let mode = std::os::unix::fs::PermissionsExt::mode(&std::fs::metadata(repo.join("run.sh")).unwrap().permissions());
    assert_eq!(mode & 0o111, 0);
    assert!(!repo.join("-new name").exists() && !repo.join("old name").exists());
    assert_eq!(s.ok(&repo, &["status", "--porcelain", "--no-renames"]), "D  \"old name\"");
    // Commit the rename by its two paths.
    std::fs::write(repo.join("-new name"), "same\n").unwrap();
    s.ok(&repo, &["add", "--", "-new name"]);
    let data = checkout::inspect(dir).unwrap();
    checkout::apply_selection(dir, &data, &[index(&data, "old name"), index(&data, "-new name")], Some("rename")).unwrap();
    assert_eq!(s.ok(&repo, &["diff", "--name-status", "-M", "HEAD^", "HEAD"]), "R100\told name\t-new name");
    assert_eq!(s.ok(&repo, &["status", "--porcelain"]), "");
}

// A staged rename's two literal rows know each other, for display only: the pairing comes from
// the staged raw diff the snapshot already read, and Stage and Commit still take each path alone.
#[test]
fn a_staged_rename_pairs_its_two_rows_for_display() {
    let s = Scratch::new("staged-rename");
    s.signing_key();
    let repo = s.dir.join("work");
    std::fs::create_dir(&repo).unwrap();
    let dir = repo.to_str().unwrap();
    s.ok(&repo, &["init", "-q"]);
    s.ok(&repo, &["config", "user.name", "Pat"]);
    s.ok(&repo, &["config", "user.email", "pat@example.invalid"]);
    for (name, text) in [("old name", "moved\n"), ("twin a", "twin\n"), ("twin b", "twin\n"), ("empty", ""), ("edited", "one\n")] {
        std::fs::write(repo.join(name), text).unwrap();
    }
    s.ok(&repo, &["add", "."]);
    s.ok(&repo, &["commit", "-qm", "base"]);
    s.ok(&repo, &["mv", "--", "old name", "-new name"]);
    // Two deletions of the same content and one copy back: no way to tell which moved.
    s.ok(&repo, &["mv", "--", "twin a", "twin c"]);
    s.ok(&repo, &["rm", "-q", "--", "twin b"]);
    // Any two empty files would pair, and an edited move is not the same content.
    s.ok(&repo, &["mv", "--", "empty", "still empty"]);
    s.ok(&repo, &["mv", "--", "edited", "edited too"]);
    std::fs::write(repo.join("edited too"), "two\n").unwrap();
    s.ok(&repo, &["add", "--", "edited too"]);
    let data = checkout::inspect(dir).unwrap();
    let status = |name: &str| data.files.iter().find(|f| f.path == name).map(|f| f.status.as_str());
    assert_eq!((status("old name"), status("-new name")), (Some("D "), Some("A ")));
    let renames = data.staged_renames();
    assert_eq!(renames.get("-new name"), Some(&checkout::Moved::From("old name".into())));
    assert_eq!(renames.get("old name"), Some(&checkout::Moved::To("-new name".into())));
    assert_eq!(renames.len(), 2, "{renames:?}");
    // The list shows the pair as one row, so it counts one file fewer than the paths.
    let new = data.files.iter().position(|f| f.path == "-new name").unwrap();
    let old = data.files.iter().position(|f| f.path == "old name").unwrap();
    assert_eq!(data.rename_pairs(), std::collections::HashMap::from([(new, old)]));
    assert_eq!(data.changed(), data.files.len() - 1);
    // Commit only the new name: the old one stays a staged deletion, and the pair stays with it.
    checkout::apply_selection(dir, &data, &[new], Some("add the new name")).unwrap();
    assert_eq!(s.ok(&repo, &["show", "--name-status", "--format=", "HEAD"]), "A\t-new name");
    let data = checkout::inspect(dir).unwrap();
    assert_eq!(data.files.iter().find(|f| f.path == "old name").map(|f| f.status.as_str()), Some("D "));
    assert!(data.staged_renames().is_empty());
}

// Git quotes a path with a quote, a tab or a byte above ASCII (core.quotepath is on by default).
// A diff names each file by its real name, which is also the key Viewed and the file list use.
#[test]
fn a_diff_names_a_file_with_special_characters_by_its_real_name() {
    let s = Scratch::new("quoted-paths");
    let repo = s.dir.join("work");
    std::fs::create_dir(&repo).unwrap();
    s.ok(&repo, &["init", "-q"]);
    std::fs::write(repo.join("old \"name\".txt"), "one\n").unwrap();
    s.ok(&repo, &["add", "."]);
    s.ok(&repo, &["commit", "-qm", "base"]);
    s.ok(&repo, &["mv", "--", "old \"name\".txt", "café menu.txt"]);
    for name in ["tab\there.txt", "with space.txt", "-dash ünï.txt", "back\\slash.txt"] {
        std::fs::write(repo.join(name), "x\n").unwrap();
    }
    s.ok(&repo, &["add", "."]);
    s.ok(&repo, &["commit", "-qm", "names"]);
    let text = s.ok(&repo, &["show", "--format=", "HEAD"]);
    assert!(text.contains(r#""b/caf\303\251 menu.txt""#) && text.contains(r#""a/tab\there.txt""#), "{text}");
    let diff = crate::model::parse_review_diff(&text);
    let files: Vec<&str> = diff.spans.iter().map(|f| f.path.as_str()).collect();
    assert_eq!(files, ["-dash ünï.txt", "back\\slash.txt", "café menu.txt", "tab\there.txt", "with space.txt"]);
    let renamed = &diff.rows[diff.spans[2].row];
    assert_eq!(renamed.detail.as_deref(), Some("old \"name\".txt"));
    assert_eq!(crate::model::path_line(&diff.spans[3].path), "tab\u{2409}here.txt");
    assert_eq!(diff.files, 5);
}

#[test]
fn checkout_watch_tracks_edits_and_the_linked_index() {
    let s = Scratch::new("checkout-watch");
    s.ok(&s.dir, &["init", "-q", "primary"]);
    let primary = s.dir.join("primary");
    std::fs::write(primary.join("one"), "original\n").unwrap();
    s.ok(&primary, &["add", "one"]);
    s.ok(&primary, &["commit", "-qm", "base"]);
    s.ok(&primary, &["worktree", "add", "-q", "../linked"]);
    let work = s.dir.join("linked");
    verify_checkout_watch(&s, &work, &primary);
    verify_checkout_watch(&s, &primary, &work);
}

fn verify_checkout_watch(s: &Scratch, work: &Path, other: &Path) {
    use std::time::{Duration, Instant};

    let dir = work.to_str().unwrap();
    let repo = locate(work, true).unwrap();
    let file = repo.work.join("one");
    let index = repo.git_dir.join("index");
    // Match the window's recovery when a late worktree creation closes the stream.
    for attempt in 0..2 {
        if attempt != 0 {
            s.ok(work, &["restore", "--staged", "--worktree", "one"]);
        }
        let (tx, rx) = async_channel::unbounded();
        let _watch = checkout::watch_changes(dir, tx, Path::to_owned).unwrap();
        // FSEvents can miss writes immediately after registration. Wait for a
        // marker on this stream before performing any of the three real actions.
        let marker = repo.work.join(format!(".watch-ready-{attempt}"));
        let changed = |action: &str, expected: &Path| {
            let ready = expected == marker;
            let start = Instant::now();
            // Native delivery under load can take ten seconds. This guards a
            // missing event, not the latency of the window's refresh.
            let timeout = Duration::from_secs(30);
            let mut next = start;
            while !rx.is_closed() {
                while let Ok(path) = rx.try_recv() {
                    if path == expected {
                        return !rx.is_closed();
                    }
                }
                assert!(start.elapsed() < timeout, "missing native notification for {action} at {expected:?}");
                if ready && Instant::now() >= next {
                    std::fs::write(&marker, "ready").unwrap();
                    std::fs::remove_file(&marker).unwrap();
                    next = Instant::now() + Duration::from_millis(250);
                }
                std::thread::sleep(Duration::from_millis(20));
            }
            false
        };
        if !changed("watch registration", &marker) {
            continue;
        }
        assert!(checkout::list(dir).unwrap().is_empty());
        while rx.try_recv().is_ok() {}
        std::fs::write(&file, "modified\n").unwrap();
        if !changed("edit", &file) {
            continue;
        }
        let before = checkout::inspect(dir).unwrap();
        assert_eq!(before.files[0].status, " M");
        assert!(checkout::preview(dir, &before.files[0]).unwrap().contains("+modified"));
        while rx.try_recv().is_ok() {}
        s.ok(work, &["add", "one"]);
        if !changed("stage", &index) {
            continue;
        }
        assert_eq!(checkout::list(dir).unwrap()[0].status, "M ");
        while rx.try_recv().is_ok() {}
        s.ok(work, &["restore", "--staged", "--worktree", "one"]);
        if !changed("restore", &file) {
            continue;
        }
        assert!(checkout::list(dir).unwrap().is_empty());
        assert!(checkout::list(other.to_str().unwrap()).unwrap().is_empty());
        return;
    }
    panic!("native checkout watch closed twice on the same worktree");
}

#[test]
fn checkout_batch_maps_literal_paths_and_skips_stale_files() {
    let s = Scratch::new("checkout-batch");
    s.ok(&s.dir, &["init", "-q", "work"]);
    let work = s.dir.join("work");
    let dir = work.to_str().unwrap();
    let names = ["colon : and space", ":(glob)*", "日本語", "binary", "stale"];
    for name in names {
        std::fs::write(work.join(name), "base\n").unwrap();
    }
    s.ok(&work, &["add", "."]);
    s.ok(&work, &["commit", "-qm", "base"]);
    for name in names {
        std::fs::write(work.join(name), format!("{name}\ndiff --git a/other b/other\n")).unwrap();
    }
    std::fs::write(work.join("binary"), b"\0data").unwrap();
    let data = checkout::inspect(dir).unwrap();
    std::fs::write(work.join("stale"), "changed again").unwrap();
    let batch = checkout::previews(dir, &data.files.iter().rev().collect::<Vec<_>>()).unwrap();
    assert_eq!(batch.len(), 4);
    assert!(!batch.contains_key("stale"));
    for file in data.files.iter().filter(|f| f.path != "stale") {
        assert_eq!(batch[&file.path], checkout::preview(dir, file).unwrap());
    }
}

#[test]
fn checkout_badge_and_file_list_agree_on_replacements_and_untracked_files() {
    let s = Scratch::new("checkout-count");
    s.ok(&s.dir, &["init", "-q", "work"]);
    let work = s.dir.join("work");
    let dir = work.to_str().unwrap();
    std::fs::write(work.join("one"), "tracked").unwrap();
    std::fs::write(work.join(".gitignore"), "hidden\n").unwrap();
    s.ok(&work, &["add", "."]);
    s.ok(&work, &["commit", "-qm", "base"]);
    s.ok(&work, &["rm", "--cached", "one"]);
    std::fs::create_dir(work.join("new")).unwrap();
    for name in ["new/two", "new/three", "hidden"] {
        std::fs::write(work.join(name), "content").unwrap();
    }
    let badge = checkout::list(dir).unwrap();
    let snapshot = checkout::inspect(dir).unwrap();
    assert_eq!(badge.len(), 3);
    assert!(badge.iter().map(|f| &f.path).eq(snapshot.files.iter().map(|f| &f.path)));
    assert!(!snapshot.files.iter().find(|f| f.path == "one").unwrap().selectable());
    assert!(checkout::list(work.join("new").to_str().unwrap()).is_err());
}

// The Review row's count: a file staged and edited again is one, each new file counts also inside
// a folder the list would show as one row, an ignored file does not, and a clean checkout is zero.
// A folder that is no checkout is a failed read, not zero.
#[test]
fn the_changed_file_count_counts_each_file_once() {
    let s = Scratch::new("checkout-count");
    s.ok(&s.dir, &["init", "-q", "work"]);
    let work = s.dir.join("work");
    let dir = work.to_str().unwrap();
    std::fs::write(work.join("one"), "tracked").unwrap();
    std::fs::write(work.join("gone"), "tracked").unwrap();
    std::fs::write(work.join(".gitignore"), "ignored\n").unwrap();
    s.ok(&work, &["add", "."]);
    s.ok(&work, &["commit", "-qm", "base"]);
    assert_eq!(checkout::changed_count(dir).unwrap(), 0);
    std::fs::write(work.join("one"), "staged").unwrap();
    s.ok(&work, &["add", "one"]);
    std::fs::write(work.join("one"), "edited again").unwrap();
    std::fs::remove_file(work.join("gone")).unwrap();
    std::fs::write(work.join("ignored"), "x").unwrap();
    std::fs::write(work.join("a name with spaces"), "x").unwrap();
    std::fs::create_dir_all(work.join("big")).unwrap();
    for n in 0..checkout::FOLDER_ROWS + 1 {
        std::fs::write(work.join("big").join(format!("f{n:04}")), "x").unwrap();
    }
    // one, gone, the spaced name, and every file of the new folder.
    assert_eq!(checkout::changed_count(dir).unwrap(), 3 + checkout::FOLDER_ROWS + 1);
    assert!(checkout::changed_count(s.dir.to_str().unwrap()).is_err());
}

// A new folder with more files than FOLDER_ROWS is one row that names its count and cannot be
// acted on; a small one is listed file by file. Opened, the large one lists every file, and an
// action takes exactly the files picked: one added to the folder afterwards is left alone.
#[test]
fn a_large_new_folder_is_one_row_until_it_is_opened() {
    let s = Scratch::new("checkout-folder");
    s.ok(&s.dir, &["init", "-q", "work"]);
    let work = s.dir.join("work");
    let dir = work.to_str().unwrap();
    std::fs::write(work.join("one"), "tracked").unwrap();
    s.ok(&work, &["add", "."]);
    s.ok(&work, &["commit", "-qm", "base"]);
    std::fs::write(work.join("one"), "edited").unwrap();
    // A name Git would read as pathspec magic unless it is passed literally.
    for (folder, files) in [(":(top)big", checkout::FOLDER_ROWS + 1), ("small/deep", 2)] {
        std::fs::create_dir_all(work.join(folder)).unwrap();
        for n in 0..files {
            std::fs::write(work.join(folder).join(format!("f{n:04}")), format!("content {n}")).unwrap();
        }
    }
    let snapshot = checkout::inspect(dir).unwrap();
    let names: Vec<_> = snapshot.files.iter().map(|f| f.path.as_str()).collect();
    // Git's order: the changed tracked file first, then the untracked paths.
    assert_eq!(names, ["one", ":(top)big/", "small/deep/f0000", "small/deep/f0001"]);
    let big = &snapshot.files[1];
    assert_eq!((big.folder, big.selectable(), big.status.as_str()), (Some(checkout::FOLDER_ROWS + 1), false, "??"));
    assert!(big.read_only_why().is_some_and(|why| why.contains("folder")));
    assert!(snapshot.files.iter().filter(|f| f.path != big.path).all(|f| f.selectable() && f.folder.is_none()));
    // The badge's list has the same rows.
    assert!(checkout::list(dir).unwrap().iter().map(|f| &f.path).eq(snapshot.files.iter().map(|f| &f.path)));
    // The folder row cannot be staged.
    assert!(checkout::apply_selection(dir, &snapshot, &[1], None).is_err());

    checkout::open_folder(dir, ":(top)big/");
    let open = checkout::inspect(dir).unwrap();
    assert_eq!(open.files.len(), checkout::FOLDER_ROWS + 1 + 3);
    assert!(open.files.iter().all(|f| f.selectable() && f.folder.is_none()));
    std::fs::write(work.join(":(top)big/later"), "added after the list").unwrap();
    let picked: Vec<usize> = (0..open.files.len()).filter(|&i| open.files[i].path.starts_with(":(top)big/")).collect();
    checkout::apply_selection(dir, &open, &picked, None).unwrap();
    let after = checkout::inspect(dir).unwrap();
    // Discard (no message) removed exactly the files that were picked.
    let left: Vec<_> = after.files.iter().filter(|f| f.path.starts_with(":(top)big/")).map(|f| (f.path.as_str(), f.status.as_str())).collect();
    assert_eq!(left, [(":(top)big/later", "??")]);
    assert_eq!(std::fs::read_dir(work.join(":(top)big")).unwrap().count(), 1);
}

#[test]
fn checkout_history_restores_an_older_action_and_refuses_conflicts() {
    use checkout::undo::{assess, history, restore_selection};

    let s = Scratch::new("checkout-history");
    let repo = s.dir.join("work");
    std::fs::create_dir(&repo).unwrap();
    let dir = repo.to_str().unwrap();
    s.ok(&repo, &["init", "-q"]);
    let put = |path: &str, body: &str| std::fs::write(repo.join(path), body).unwrap();
    put("first", "original");
    put("keep", "original");
    s.ok(&repo, &["add", "."]);
    s.ok(&repo, &["commit", "-m", "base"]);
    put("first", "staged");
    s.ok(&repo, &["add", "first"]);
    put("first", "work");
    checkout::apply_selection(dir, &checkout::inspect(dir).unwrap(), &[0], None).unwrap();
    put("next", "new file");
    put("other", "also new");
    checkout::apply_selection(dir, &checkout::inspect(dir).unwrap(), &[0, 1], None).unwrap();
    put("keep", "unrelated");
    s.ok(&repo, &["add", "keep"]);
    let mut rows = history(dir, true);
    assert_eq!(rows.len(), 2);
    assert_eq!(rows[0].paths().collect::<Vec<_>>(), ["next", "other"]);
    assert!(rows[1].paths().eq(["first"]));
    assess(dir, &checkout::inspect(dir).unwrap(), &mut rows);
    assert!(rows.iter().all(|r| r.blocked.is_none()));

    // A file created after the menu opened must block this entire batch.
    put("other", "newer");
    assert!(restore_selection(dir, &rows[0]).is_err());
    assert!(!repo.join("next").exists());
    assess(dir, &checkout::inspect(dir).unwrap(), &mut rows);
    assert_eq!(rows[0].blocked.as_deref(), Some("File exists · other"));
    assert_eq!(rows[0].preview(dir, 0).unwrap(), "New file\n+new file\n");
    assert_eq!(rows[0].preview(dir, 1).unwrap(), "New file\n+also new\n");
    assert!(rows[0].preview(dir, 2).is_err());
    let patch = rows[1].preview(dir, 0).unwrap();
    let (stage, work) = patch.split_once("Working tree\n").unwrap();
    assert!(stage.contains("-original") && stage.contains("+staged"));
    assert!(work.contains("-staged") && work.contains("+work"));
    assert_eq!(s.ok(&repo, &["show", ":first"]), "original");
    assert!(rows[1].blocked.is_none());
    restore_selection(dir, &rows[1]).unwrap();
    assert_eq!(s.ok(&repo, &["show", ":keep"]), "unrelated");
    assert_eq!(s.ok(&repo, &["show", ":first"]), "staged");
    assert_eq!(std::fs::read_to_string(repo.join("first")).unwrap(), "work");
    assert_eq!(std::fs::read_to_string(repo.join("other")).unwrap(), "newer");
    assert!(restore_selection(dir, &rows[1]).is_err());
    assert_eq!(history(dir, true).len(), 1);

    std::fs::remove_file(repo.join("other")).unwrap();
    assess(dir, &checkout::inspect(dir).unwrap(), &mut rows);
    assert!(rows[0].blocked.is_none());
    restore_selection(dir, &rows[0]).unwrap();
    assert_eq!(std::fs::read_to_string(repo.join("other")).unwrap(), "also new");
    assert!(history(dir, true).is_empty());
}

#[test]
fn committed_pictures_come_from_the_patch_even_after_the_worktree_moves() {
    let s = Scratch::new("committed-pictures");
    let repo = s.dir.join("work");
    std::fs::create_dir_all(&repo).unwrap();
    let dir = repo.to_str().unwrap();
    s.ok(&repo, &["init", "-q"]);
    let put = |name: &str, bytes: &[u8]| std::fs::write(repo.join(name), bytes).unwrap();
    put("logo.png", b"old\0picture");
    put("gone.png", b"gone\0picture");
    s.ok(&repo, &["add", "."]);
    s.ok(&repo, &["commit", "-m", "base"]);
    put("logo.png", b"new\0picture");
    put("added.png", b"added\0picture");
    std::fs::remove_file(repo.join("gone.png")).unwrap();
    s.ok(&repo, &["add", "-A"]);
    s.ok(&repo, &["commit", "-m", "change"]);
    put("logo.png", b"local\0picture");
    let (_, patch) = crate::live::commit_show(dir, "HEAD");
    let diff = crate::model::parse_review_diff(&patch);
    assert_eq!(diff.blobs.len(), 3, "{patch}");
    let bytes = |name: &str, limit: u64| {
        let file = diff.spans.iter().find(|file| file.path == name).unwrap();
        let (row, pair) = diff.blobs.range(file.row..file.end).next().unwrap();
        assert_eq!(diff.rows[*row].text, "Binary file");
        pair.each_ref().map(|id| checkout::review_bytes(dir, None, id, limit))
    };
    assert_eq!(bytes("logo.png", 11), [Some(b"old\0picture".to_vec()), Some(b"new\0picture".to_vec())]);
    assert_eq!(bytes("logo.png", 10), [None, None]);
    assert_eq!(bytes("added.png", 128), [None, Some(b"added\0picture".to_vec())]);
    assert_eq!(bytes("gone.png", 128), [Some(b"gone\0picture".to_vec()), None]);
    assert!(checkout::review_bytes(dir, None, "HEAD:logo.png", 128).is_none());
}

#[test]
fn binary_object_names_belong_to_one_note_and_change_its_viewed_mark() {
    let patch = |a: &str, b: &str| {
        crate::model::parse_review_diff(&format!(
            "diff --git a/a b/b\nrename from a\nrename to b\nindex {a}..{b} 100644\nBinary files a/a and b/b differ\n\
             diff --git a/c b/c\nBinary files a/c and b/c differ\n"
        ))
    };
    let a = "a".repeat(64);
    let b = "b".repeat(64);
    let diff = patch(&a, &b);
    assert_eq!(diff.blobs.len(), 1);
    assert_eq!(diff.blobs[&1], [a.clone(), b.clone()]);
    assert_eq!(diff.rows[0].detail.as_deref(), Some("a"));
    assert_eq!(diff.spans[0].path, "b");
    assert_ne!(diff.spans[0].sum, patch(&a, &"c".repeat(64)).spans[0].sum);
    assert!(patch("1234567", "7654321").blobs.is_empty());
    assert!(patch(&a, &"-".repeat(64)).blobs.is_empty());
}

// An earlier version is read from the commit the changes are measured from, exactly as stored,
// only for a file that commit can have, and never past the limit.
#[test]
fn a_changed_files_earlier_version_is_read_from_the_last_commit_within_a_limit() {
    let s = Scratch::new("checkout-old-bytes");
    let repo = s.dir.join("work");
    std::fs::create_dir_all(repo.join("art")).unwrap();
    let dir = repo.to_str().unwrap();
    s.ok(&repo, &["init", "-q"]);
    let put = |name: &str, bytes: &[u8]| std::fs::write(repo.join(name), bytes).unwrap();
    put("art/logo.png", b"old\0picture");
    put("gone.png", b"gone\0picture");
    put("big.bin", &[7u8; 4096]);
    s.ok(&repo, &["add", "."]);
    s.ok(&repo, &["commit", "-m", "base"]);
    put("art/logo.png", b"new\0picture");
    s.ok(&repo, &["add", "art/logo.png"]);
    put("art/logo.png", b"newer\0picture");
    std::fs::remove_file(repo.join("gone.png")).unwrap();
    put("big.bin", &[8u8; 4096]);
    put("fresh.png", b"fresh\0picture");
    put("added.png", b"added\0picture");
    s.ok(&repo, &["add", "added.png"]);
    let snapshot = checkout::inspect(dir).unwrap();
    let old = |name: &str, limit: u64| snapshot.old_bytes(dir, snapshot.files.iter().find(|f| f.path == name).unwrap(), limit);
    // Staged and changed again: still the commit's version, not the staged one.
    assert_eq!(old("art/logo.png", 1024).as_deref(), Some(&b"old\0picture"[..]));
    assert_eq!(old("gone.png", 1024).as_deref(), Some(&b"gone\0picture"[..]));
    assert_eq!(old("big.bin", 4096).map(|b| b.len()), Some(4096));
    assert_eq!(old("big.bin", 4095), None);
    assert_eq!(old("fresh.png", 1024), None);
    assert_eq!(old("added.png", 1024), None);
    assert_eq!(snapshot.base().len(), 40);
    // The working file is read only while it is the one the review read, and within the limit.
    let file = |name: &str| snapshot.files.iter().find(|f| f.path == name).unwrap();
    assert_eq!(checkout::working_bytes(dir, file("fresh.png"), 1024).as_deref(), Some(&b"fresh\0picture"[..]));
    assert_eq!(checkout::working_bytes(dir, file("big.bin"), 4095), None);
    assert_eq!(checkout::working_bytes(dir, file("gone.png"), 1024), None);
    assert!(file("fresh.png").version().is_some_and(|v| v.len() == 64) && file("gone.png").version().is_none());
    put("fresh.png", b"changed\0since");
    assert_eq!(checkout::working_bytes(dir, file("fresh.png"), 1024), None);
}

#[test]
fn checkout_history_previews_the_saved_commit_after_head_moves() {
    use checkout::undo::{assess, history};
    let s = Scratch::new("checkout-history-preview");
    let repo = s.dir.join("work");
    std::fs::create_dir(&repo).unwrap();
    let dir = repo.to_str().unwrap();
    s.ok(&repo, &["init", "-q"]);
    let put = |name: &str, text: &str| std::fs::write(repo.join(name), text).unwrap();
    put("edit", "original\n");
    put("missing", "deleted\n");
    s.ok(&repo, &["add", "."]);
    s.ok(&repo, &["commit", "-m", "base"]);
    put("edit", "saved\n");
    std::fs::remove_file(repo.join("missing")).unwrap();
    put("new", "new file\n");
    s.ok(&repo, &["add", "new", "edit"]);
    put("edit", "working\n");
    put("binary", "a\0b");
    let snapshot = checkout::inspect(dir).unwrap();
    checkout::apply_selection(dir, &snapshot, &[0, 1, 2, 3], None).unwrap();
    put("edit", "later commit\n");
    s.ok(&repo, &["commit", "-am", "move"]);
    put("edit", "later staging\n");
    s.ok(&repo, &["add", "edit"]);
    put("edit", "later work\n");
    let mut rows = history(dir, true);
    assess(dir, &checkout::inspect(dir).unwrap(), &mut rows);
    let u = &rows[0];
    assert!(u.blocked.is_some());
    let preview = |name: &str| u.preview(dir, u.paths().position(|p| p == name).unwrap());
    let patch = preview("edit").unwrap();
    assert!(patch.contains("-original\n+saved") && patch.contains("-saved\n+working"));
    assert!(!patch.contains("later") && !patch.contains("new file"));
    assert!(preview("missing").unwrap().contains("-deleted"));
    assert!(preview("new").unwrap().contains("+new file"));
    assert!(preview("binary").unwrap().contains("Binary file"));
    assert_eq!(s.ok(&repo, &["show", ":edit"]), "later staging");
    assert_eq!(std::fs::read_to_string(repo.join("edit")).unwrap(), "later work\n");
    assert!(u.preview(s.dir.to_str().unwrap(), 0).is_err());
    std::fs::write(u.backup().join("files/edit"), "tampered").unwrap();
    assert!(preview("edit").is_err());
    std::fs::write(u.backup().join("staged.patch"), "tampered").unwrap();
    assert!(preview("new").is_err());
}

#[test]
fn checkout_hunk_history_keeps_only_the_selected_patch_and_reverse_edits() {
    use checkout::hunks::{self, Pick, Selection};
    use checkout::undo::{assess, history, restore_selection};
    let s = Scratch::new("checkout-compact");
    let repo = s.dir.join("work");
    std::fs::create_dir(&repo).unwrap();
    let dir = repo.to_str().unwrap();
    s.ok(&repo, &["init", "-q"]);
    let file = repo.join("edit");
    let unchanged = "unchanged line 0123456789 abcdefghijklmnopqrstuvwxyz\n".repeat(200_000);
    std::fs::write(&file, format!("a\n{unchanged}end")).unwrap();
    s.ok(&repo, &["add", "."]);
    s.ok(&repo, &["commit", "-m", "base"]);
    let staged = format!("á\n{unchanged}end");
    std::fs::write(&file, &staged).unwrap();
    s.ok(&repo, &["add", "edit"]);
    let work = format!("á\n{unchanged}é");
    std::fs::write(&file, &work).unwrap();
    for n in [1, 0] {
        let data = checkout::inspect(dir).unwrap();
        let f = &data.files[0];
        let digest = hunks::digest(f, &checkout::preview(dir, f).unwrap()).unwrap();
        let pick = Selection::from([(0, Pick::Hunks { digest, ids: [n].into() })]);
        checkout::write(dir, &data, &pick, None).unwrap();
    }
    let mut entries = history(dir, true);
    assert_eq!(entries.len(), 2);
    assess(dir, &checkout::inspect(dir).unwrap(), &mut entries);
    assert!(entries[0].blocked.is_none());
    assert_eq!(entries[1].blocked.as_deref(), Some("Restore the newer discard first"));
    let first = entries[0].preview(dir, 0).unwrap();
    let last = entries[1].preview(dir, 0).unwrap();
    assert!(first.starts_with("Staged\n") && first.contains("-a\n+á") && !first.contains("+é"));
    assert!(last.starts_with("Working tree\n") && last.contains("-end") && last.contains("+é") && !last.contains("+á"));
    let mut bytes = 0;
    for entry in &entries {
        assert!(!entry.backup().join("files").exists());
        for saved in std::fs::read_dir(entry.backup()).unwrap() {
            let meta = saved.unwrap().metadata().unwrap();
            assert!(meta.is_file());
            bytes += meta.len();
        }
    }
    println!("Two hunk discards from {} bytes retained {bytes} bytes", work.len());
    assert!(bytes < 8192);
    let delta = entries[0].backup().join("hunk.json");
    let original = std::fs::read(&delta).unwrap();
    std::fs::write(&delta, "{}").unwrap();
    assert!(entries[0].preview(dir, 0).is_err());
    assert!(restore_selection(dir, &entries[0]).is_err());
    std::fs::write(&delta, original).unwrap();
    // A newer, unrelated discard must survive both hunk restores.
    std::fs::write(repo.join("other"), "unrelated").unwrap();
    checkout::apply_selection(dir, &checkout::inspect(dir).unwrap(), &[0], None).unwrap();
    restore_selection(dir, &entries[0]).unwrap();
    assert_eq!(std::fs::read_to_string(&file).unwrap(), staged);
    assess(dir, &checkout::inspect(dir).unwrap(), &mut entries);
    assert!(entries[1].blocked.is_none());
    restore_selection(dir, &entries[1]).unwrap();
    assert_eq!(std::fs::read_to_string(&file).unwrap(), work);
    assert!(s.ok(&repo, &["show", ":edit"]) == staged);
    assert!(!repo.join("other").exists());
    let remaining = history(dir, true);
    assert_eq!(remaining.len(), 1);
    assert!(remaining[0].paths().eq(["other"]));
    restore_selection(dir, &remaining[0]).unwrap();
}

#[test]
fn checkout_hunk_commit_discard_undo_and_draft_isolate_the_selection() {
    use checkout::hunks::{self, Pick, Selection};
    let scratch = Scratch::new("checkout-hunks");
    scratch.signing_key();
    let repo = &scratch.dir.join("work");
    std::fs::create_dir(repo).unwrap();
    let dir = repo.to_str().unwrap();
    let git = |args: &[&str]| scratch.ok(repo, args);
    git(&["init", "-q"]);
    git(&["config", "user.name", "Pat"]);
    git(&["config", "user.email", "pat@example.invalid"]);
    let text = |a: &str, b: &str, c: &str| format!("{a}\n1\n2\n3\n4\n5\n6\n7\n8\n{b}\n1\n2\n3\n4\n5\n6\n7\nprivate context\n{c}");
    let put = |body: String| std::fs::write(repo.join("edit"), body).unwrap();
    put(text("first", "second", "last"));
    git(&["add", "edit"]);
    git(&["commit", "-m", "base"]);
    std::fs::write(repo.join("other"), "other secret").unwrap();
    put(text("staged\nextra", "second", "last"));
    git(&["add", "other", "edit"]);
    let work = text("staged\nextra", "unused", "chosen");
    put(work.clone());
    let data = checkout::inspect(dir).unwrap();
    assert_eq!(data.stats["edit"], (4, 3));
    let i = data.files.iter().position(|f| f.path == "edit").unwrap();
    let pick = |data: &checkout::Snapshot, n| {
        let f = &data.files[i];
        let patch = checkout::preview(dir, f).unwrap();
        Selection::from([(i, Pick::Hunks { digest: hunks::digest(f, &patch).unwrap(), ids: [n].into() })])
    };
    let last = pick(&data, 2);
    let patch = checkout::draft_patch(dir, &data, &last).unwrap();
    assert!(patch.contains("+chosen") && patch.contains("-last"), "{patch}");
    for hidden in ["private context", "unused", "staged", "extra", "other"] {
        assert!(!patch.contains(hidden), "{patch}");
    }
    let receipt = checkout::write(dir, &data, &last, None).unwrap().unwrap();
    assert_eq!(std::fs::read_to_string(repo.join("edit")).unwrap(), text("staged\nextra", "unused", "last"));
    assert_eq!(git(&["show", ":edit"]), text("staged\nextra", "second", "last"));
    let undo = checkout::undo::latest(dir).unwrap();
    // Repeated one-click discards unwind one at a time, newest first.
    let next = checkout::inspect(dir).unwrap();
    assert!(receipt.matches(&data, &next, Some(&undo)));
    assert!(!receipt.matches(&data, &next, None));
    put(text("staged\nextra", "edited since discard", "last"));
    assert!(!receipt.matches(&data, &checkout::inspect(dir).unwrap(), Some(&undo)));
    put(text("staged\nextra", "unused", "last"));
    checkout::write(dir, &next, &pick(&next, 1), None).unwrap();
    assert!(!receipt.matches(&data, &next, checkout::undo::latest(dir).as_ref()));
    assert_eq!(std::fs::read_to_string(repo.join("edit")).unwrap(), text("staged\nextra", "second", "last"));
    assert!(checkout::undo::restore_selection(dir, &undo).is_err());
    checkout::undo::restore_selection(dir, &checkout::undo::latest(dir).unwrap()).unwrap();
    assert_eq!(std::fs::read_to_string(repo.join("edit")).unwrap(), text("staged\nextra", "unused", "last"));
    checkout::undo::restore_selection(dir, &undo).unwrap();
    assert_eq!(std::fs::read_to_string(repo.join("edit")).unwrap(), work);
    let staged_discard = checkout::write(dir, &data, &pick(&data, 0), None).unwrap().unwrap();
    let after = checkout::inspect(dir).unwrap();
    assert!(!after.same_base(&data));
    assert!(staged_discard.matches(&data, &after, checkout::undo::latest(dir).as_ref()));
    assert_eq!(git(&["show", ":edit"]), text("first", "second", "last"));
    assert_eq!(std::fs::read_to_string(repo.join("edit")).unwrap(), text("first", "unused", "chosen"));
    checkout::undo::restore_selection(dir, &checkout::undo::latest(dir).unwrap()).unwrap();
    checkout::write(dir, &data, &last, Some("change last")).unwrap();
    assert_eq!(git(&["show", "HEAD:edit"]), text("first", "second", "chosen"));
    assert_eq!(git(&["show", ":edit"]), text("staged\nextra", "second", "chosen"));
    assert_eq!(git(&["show", ":other"]), "other secret");
    assert_eq!(std::fs::read_to_string(repo.join("edit")).unwrap(), work);
    assert!(checkout::draft_patch(dir, &data, &last).is_err());
    let fresh = checkout::inspect(dir).unwrap();
    let staged = pick(&fresh, 0);
    checkout::write(dir, &fresh, &staged, Some("commit staged only")).unwrap();
    assert_eq!(git(&["show", "HEAD:edit"]), text("staged\nextra", "second", "chosen"));
    assert_eq!(git(&["diff", "--name-only"]), "edit");
    assert_eq!(git(&["diff", "--cached", "--name-only"]), "other");
}

#[test]
fn checkout_hunks_refuse_overlap_stale_edits_and_stale_undo() {
    use checkout::hunks::{self, Pick, Selection};
    let s = Scratch::new("checkout-overlap");
    let repo = &s.dir.join("work");
    std::fs::create_dir(repo).unwrap();
    let dir = repo.to_str().unwrap();
    s.ok(repo, &["init", "-q"]);
    let put = |bytes: &str| std::fs::write(repo.join("edit"), bytes).unwrap();
    put("old\n");
    s.ok(repo, &["add", "edit"]);
    s.ok(repo, &["commit", "-m", "base"]);
    put("staged\n");
    s.ok(repo, &["add", "edit"]);
    put("working\n");
    let data = checkout::inspect(dir).unwrap();
    let f = &data.files[0];
    let digest = hunks::digest(f, &checkout::preview(dir, f).unwrap()).unwrap();
    let choice = Selection::from([(0, Pick::Hunks { digest, ids: [1].into() })]);
    assert!(checkout::draft_patch(dir, &data, &choice).unwrap_err().to_string().contains("overlap"));
    put("different\n");
    assert!(checkout::write(dir, &data, &choice, None).is_err());
    put("working\n");
    checkout::write(dir, &data, &choice, None).unwrap();
    let undo = checkout::undo::latest(dir).unwrap();
    s.ok(repo, &["reset", "-q", "HEAD", "--", "edit"]);
    let mut history = checkout::undo::history(dir, true);
    checkout::undo::assess(dir, &checkout::inspect(dir).unwrap(), &mut history);
    assert_eq!(history[0].blocked.as_deref(), Some("Staging changed"));
    assert!(checkout::undo::restore_selection(dir, &undo).is_err());
    assert_eq!(std::fs::read_to_string(repo.join("edit")).unwrap(), "staged\n");
}

#[test]
fn checkout_hunks_do_not_fuse_lines_or_publish_uncommitted_draft_objects() {
    use checkout::hunks::{self, Pick, Selection};
    let s = Scratch::new("checkout-hunk-ends");
    let repo = &s.dir.join("work");
    std::fs::create_dir(repo).unwrap();
    let dir = repo.to_str().unwrap();
    s.ok(repo, &["init", "-q"]);
    let put = |bytes: &str| std::fs::write(repo.join("edit"), bytes).unwrap();
    put("first");
    s.ok(repo, &["add", "edit"]);
    s.ok(repo, &["commit", "-m", "base"]);
    put("first\n");
    s.ok(repo, &["add", "edit"]);
    put("first\nnext\n");
    let data = checkout::inspect(dir).unwrap();
    let f = &data.files[0];
    let digest = hunks::digest(f, &checkout::preview(dir, f).unwrap()).unwrap();
    let pick = |n| Selection::from([(0, Pick::Hunks { digest, ids: [n].into() })]);
    assert!(checkout::draft_patch(dir, &data, &pick(1)).unwrap_err().to_string().contains("overlap"));
    assert!(checkout::write(dir, &data, &pick(0), None).is_err());
    assert_eq!(std::fs::read_to_string(repo.join("edit")).unwrap(), "first\nnext\n");
    let oid = s.ok(repo, &["hash-object", "edit"]);
    let whole = Selection::from([(0, Pick::File)]);
    assert!(checkout::draft_patch(dir, &data, &whole).unwrap().contains("+next"));
    assert!(!s.plain(repo, &["cat-file", "-e", &oid]).status.success());
}

/// A pasted clone address passes only as https, ssh or `user@host:path`, never as an option, a
/// program, a local folder or with a secret in it.
#[test]
fn a_clone_takes_only_an_https_or_ssh_address_and_never_an_option() {
    for ok in ["https://git.example.com/team/app.git", "ssh://git@git.example.com/team/app.git", "git@git.example.com:team/app.git", " https://h/a "] {
        assert!(clone_url(ok).is_ok(), "{ok} is refused");
    }
    for bad in [
        "",
        "-uhttps://h/a",
        "--upload-pack=touch /tmp/x",
        "ext::sh -c touch% /tmp/x",
        "file:///Users/you/app",
        "/Users/you/app",
        "./app",
        "http://h/a",
        "git://h/a",
        "ssh://-oProxyCommand=touch/a",
        "ssh://git@-oProxyCommand=x/a",
        "-x@h:a",
        "git@-h:a",
        "@h:a",
        "https://token@h/a",
        "https://user:secret@h/a",
        "ssh://git:secret@h/a",
        "https://h",
        "git@h:",
        "https://h/a b",
        "https://h/a\nb",
        "dir/git@h:a",
    ] {
        assert!(clone_url(bad).is_err(), "{bad:?} passes");
    }
    assert_eq!(clone_url("https://token@h/a").unwrap_err(), clone_url("ssh://git:pw@h/a").unwrap_err());
    assert_eq!(clone_name("https://h/team/recipe-box.git"), "recipe-box");
    assert_eq!(clone_name("git@h:recipe-box"), "recipe-box");
    assert_eq!(clone_name("ssh://h/team/app/"), "app");
}

/// A new branch is published only under a name Git takes as it is, to a remote listed by name
/// that a server answers for.
#[test]
fn a_new_branch_is_published_only_by_checked_names_to_a_network_remote() {
    for ok in ["main", "feature/login", "fix-12_b.v2", "a.b", "user@host"] {
        assert!(branch_name_ok(ok), "{ok} is refused");
    }
    for bad in ["", "-x", "--force", "@", "a..b", "a@{1}", "a b", "a\tb", "a\nb", "a\u{7f}", "a~1", "a^", "a:b", "a?", "a*", "a[", "a\\b", "a.", "/a", "a/", "a//b", ".a", "a/.b", "a.lock", "a/b.lock", "a\u{200B}b", "a\u{200F}", "\u{202E}a", "a\u{2066}b", "\u{FEFF}a", "a\u{00AD}b", "a\u{034F}", "\u{061C}a", "a\u{FE00}b", "a\u{FE0F}"] {
        assert!(!branch_name_ok(bad), "{bad:?} passes");
    }
    for ok in ["origin", "up-stream", "my_remote.2"] {
        assert!(remote_name_ok(ok), "{ok} is refused");
    }
    for bad in ["", "-o", ".x", "a b", "a/b", "a;b", "ori\ngin"] {
        assert!(!remote_name_ok(bad), "{bad:?} passes");
    }
    for ok in ["https://h/a.git", "http://h/a", "ssh://git@h/a", "git://h/a", "git@github.com:team/app.git", "h:a"] {
        assert!(network_url(ok), "{ok} is refused");
    }
    for bad in ["", "/Users/pat/app.git", "./app", "../app", "file:///x", "ext::sh -c x", "-u", "dir/h:a", ":a", "ftp://h/a", "https://h/a b", "ssh://-oProxyCommand=x/a", "u@-oX:p", "ssh://h/-a", "h:-a", "ssh://@h/a", "https:///a", "-u@h:a", "ssh://[-oX]/a", "u@[-x]:a", "ssh://%2DoProxyCommand=x/a", "ssh://%2d@h/a", "ssh://h/%2Da", "h:%2da"] {
        assert!(!network_url(bad), "{bad:?} passes");
    }
    let r = |list: &[(&str, &str)]| list.iter().map(|(n, u)| (n.to_string(), u.to_string())).collect::<Vec<_>>();
    assert_eq!(publish_remote(&r(&[]), "main"), Err(NO_REMOTE));
    assert_eq!(publish_remote(&r(&[("fork", "git@h:a")]), "main"), Ok("fork"));
    assert_eq!(publish_remote(&r(&[("up", "git@h:a"), ("origin", "https://h/a")]), "main"), Ok("origin"));
    assert_eq!(publish_remote(&r(&[("up", "git@h:a"), ("mine", "https://h/a")]), "main"), Err(NO_ORIGIN));
    assert_eq!(publish_remote(&r(&[("origin", "/Users/pat/a.git")]), "main"), Err(LOCAL_PUBLISH));
    // Every address a push reaches counts, not only the first.
    assert_eq!(publish_remote(&r(&[("origin", "https://h/a\ngit@h:a")]), "main"), Ok("origin"));
    assert_eq!(publish_remote(&r(&[("origin", "https://h/a\n/Users/pat/a.git")]), "main"), Err(LOCAL_PUBLISH));
    assert_eq!(publish_remote(&r(&[("origin", "")]), "main"), Err(LOCAL_PUBLISH));
    assert_eq!(publish_remote(&r(&[("-o", "https://h/a")]), "main"), Err(ODD_NAME));
    assert_eq!(publish_remote(&r(&[("origin", "https://h/a")]), "a..b"), Err(ODD_NAME));
    // The command a person copies where co:op does not set the upstream.
    assert_eq!(upstream_command("origin", "feature/login").as_deref(), Ok("git push -u origin refs/heads/feature/login:refs/heads/feature/login"));
    assert_eq!(upstream_command("-o", "main"), Err(ODD_NAME));
    assert_eq!(upstream_command("origin", "a;rm -rf x"), Err(ODD_NAME));
}

/// A relative backlink is walked from the git dir's own handle. The box points its checkout at
/// `worktrees/W` inside itself, makes that a link to a victim repository's `worktrees` while the
/// git dir opens, and puts its own folder back before the backlink is read: the victim's genuine
/// `../../../W/.git` then names the box's checkout by path, but not from the victim's real folder.
#[test]
fn a_relative_backlink_is_walked_from_the_git_dir_it_was_read_from() {
    let s = Scratch::new("backlink");
    let victim = s.dir.join("victim");
    s.ok(&s.dir, &["init", "-q", "victim"]);
    s.ok(&victim, &["commit", "-q", "--allow-empty", "-m", "Victim"]);
    s.ok(&victim, &["remote", "add", "origin", "https://example.invalid/victim.git"]);
    s.ok(&victim, &["worktree", "add", "-q", "-b", "w", "W"]);
    // What git 2.48 writes with worktree.useRelativePaths for a worktree at victim/W.
    std::fs::write(victim.join(".git/worktrees/W/gitdir"), "../../../W/.git\n").unwrap();
    let kept = |name: &str| std::fs::read(victim.join(".git").join(name)).unwrap();
    let (config, head) = (kept("config"), kept("HEAD"));
    // The box's checkout, named W, with worktrees/W of its own so the pointer resolves inside it.
    let here = s.dir.join("box/W");
    std::fs::create_dir_all(here.join("worktrees/W")).unwrap();
    std::fs::write(here.join(".git"), "gitdir: worktrees/W\n").unwrap();
    let (own, theirs) = (here.join("worktrees"), victim.join(".git/worktrees"));
    let flip = move |step: &str| match step {
        "open" => {
            std::fs::rename(&own, own.with_extension("real")).unwrap();
            std::os::unix::fs::symlink(&theirs, &own).unwrap();
        }
        "backlink" => {
            std::fs::remove_file(&own).unwrap();
            std::fs::rename(own.with_extension("real"), &own).unwrap();
        }
        _ => {}
    };
    BETWEEN.with(|b| *b.borrow_mut() = Some(Box::new(flip)));
    let path = here.to_string_lossy().into_owned();
    let refused = set_upstream(&path, "w", "origin");
    BETWEEN.with(|b| *b.borrow_mut() = None);
    assert!(refused.is_err());
    assert_eq!(kept("config"), config);
    assert_eq!(kept("HEAD"), head);
    assert!(std::fs::symlink_metadata(victim.join(".git/config.lock")).is_err());
}

/// A checkout at `<X>/worktrees/<name>` that names itself as its git dir would prove `X` as its
/// common dir: refused, even when `X` looks like a repository.
#[test]
fn a_checkout_cannot_prove_itself_its_own_git_dir() {
    let s = Scratch::new("selfproof");
    let here = s.dir.join("x/worktrees/self");
    std::fs::create_dir_all(&here).unwrap();
    std::fs::create_dir_all(s.dir.join("x/objects")).unwrap();
    std::fs::write(s.dir.join("x/HEAD"), "ref: refs/heads/main\n").unwrap();
    std::fs::write(here.join(".git"), "gitdir: .\n").unwrap();
    std::fs::write(here.join("commondir"), "../..\n").unwrap();
    std::fs::write(here.join("gitdir"), format!("{}\n", std::fs::canonicalize(&here).unwrap().join(".git").display())).unwrap();
    assert!(locate(&here, false).is_err());
}

/// A `Dir` reads and writes only files right in its folder.
#[test]
fn a_dir_takes_only_a_file_name_of_its_own() {
    let s = Scratch::new("dirnames");
    std::fs::write(s.dir.join("f"), "x").unwrap();
    let d = Dir::open(&s.dir).unwrap();
    assert_eq!(d.read("f", 10).unwrap(), b"x");
    for bad in ["", ".", "..", "../f", "a/b", "/etc/hosts"] {
        assert!(d.read(bad, 10).is_err(), "{bad:?} is read");
        assert!(d.remove(bad).is_err(), "{bad:?} is removed");
    }
    assert!(Dir::open_as(&s.dir, (0, 0)).is_err(), "another folder's id is refused");
}

/// After a publishing push, the branch follows the remote: exactly its two keys are written in the
/// repository's own config, and a refused or failed write leaves the config as it was.
#[test]
fn setting_the_upstream_writes_two_keys_or_nothing() {
    let s = Scratch::new("upstream");
    let work = s.dir.join("work");
    s.ok(&s.dir, &["init", "-q", "--bare", "origin.git"]);
    s.ok(&s.dir, &["clone", "-q", "origin.git", "work"]);
    s.ok(&work, &["commit", "-q", "--allow-empty", "-m", "First"]);
    s.ok(&work, &["switch", "-q", "-c", "fresh"]);
    let path = work.to_string_lossy().into_owned();
    let config = || std::fs::read_to_string(work.join(".git/config")).unwrap();
    let before = config();
    // Refused before anything is written: an odd name, or a remote the repository does not list.
    assert!(set_upstream(&path, "-x", "origin").is_err());
    assert!(set_upstream(&path, "fresh", "--global").is_err());
    assert!(set_upstream(&path, "fresh", "elsewhere").is_err());
    assert_eq!(config(), before);
    // A write Git cannot do (its lock is taken) fails and changes nothing.
    let lock = work.join(".git/config.lock");
    std::fs::write(&lock, "").unwrap();
    assert!(set_upstream(&path, "fresh", "origin").is_err());
    std::fs::remove_file(&lock).unwrap();
    assert_eq!(config(), before);
    // A config the box swapped for a link to another file fails, and that file stays as it was.
    let outside = s.dir.join("outside");
    std::fs::write(&outside, "keep\n").unwrap();
    std::fs::rename(work.join(".git/config"), work.join(".git/config.real")).unwrap();
    std::os::unix::fs::symlink(&outside, work.join(".git/config")).unwrap();
    assert!(set_upstream(&path, "fresh", "origin").is_err());
    assert_eq!(std::fs::read(&outside).unwrap(), b"keep\n");
    assert!(std::fs::symlink_metadata(work.join(".git/config")).unwrap().file_type().is_symlink());
    std::fs::remove_file(work.join(".git/config")).unwrap();
    std::fs::rename(work.join(".git/config.real"), work.join(".git/config")).unwrap();
    // A config that changed between the read and the put is refused, and the change stays alone.
    let changed = format!("{before}[core]\n\tnote = meanwhile\n");
    assert!(set_upstream_with(&path, "fresh", "origin", || {}, || std::fs::write(work.join(".git/config"), &changed).unwrap()).is_err());
    assert_eq!(config(), changed);
    std::fs::write(work.join(".git/config"), &before).unwrap();
    // `.git` swapped for a link to another folder once the repository was found, or once the copy
    // was written: nothing is read, locked or written there.
    let elsewhere = s.dir.join("elsewhere");
    std::fs::create_dir(&elsewhere).unwrap();
    std::fs::write(elsewhere.join("config"), "[user]\n\tname = kept\n").unwrap();
    let swap = || {
        std::fs::rename(work.join(".git"), work.join(".git-real")).unwrap();
        std::os::unix::fs::symlink(&elsewhere, work.join(".git")).unwrap();
    };
    let unswap = || {
        std::fs::remove_file(work.join(".git")).unwrap();
        std::fs::rename(work.join(".git-real"), work.join(".git")).unwrap();
    };
    assert!(set_upstream_with(&path, "fresh", "origin", swap, || {}).is_err());
    unswap();
    assert_eq!(config(), before);
    // Swapped once the folder is open: the write goes to the folder that was found, never to the
    // one the link names.
    assert!(set_upstream_with(&path, "fresh", "origin", || {}, swap).is_ok());
    unswap();
    assert_eq!(std::fs::read(elsewhere.join("config")).unwrap(), b"[user]\n\tname = kept\n");
    assert!(std::fs::symlink_metadata(elsewhere.join("config.lock")).is_err(), "no lock is left in the other folder");
    assert_ne!(config(), before);
    std::fs::write(work.join(".git/config"), &before).unwrap();
    // A linked worktree's branch follows its remote through the repository's own config, which
    // `locate` proved through folder handles from both ends.
    std::fs::create_dir(s.dir.join("one")).unwrap();
    s.ok(&work, &["worktree", "add", "-q", "-b", "side", "../one/side"]);
    let linked = s.dir.join("one/side").to_string_lossy().into_owned();
    set_upstream(&linked, "side", "origin").unwrap();
    let after = config();
    assert_eq!(after.strip_prefix(before.as_str()), Some("[branch \"side\"]\n\tremote = origin\n\tmerge = refs/heads/side\n"), "{after}");
    std::fs::write(work.join(".git/config"), &before).unwrap();
    // Another repository with a worktree of the same name. Once this worktree's git dir is open,
    // its path is flipped to a link to the other repository's: `commondir` then leads there, and
    // the proof through handles refuses it, writing nothing in either.
    s.ok(&s.dir, &["init", "-q", "other"]);
    let other = s.dir.join("other");
    s.ok(&other, &["commit", "-q", "--allow-empty", "-m", "Other"]);
    s.ok(&other, &["remote", "add", "origin", "https://example.invalid/other.git"]);
    std::fs::create_dir(s.dir.join("two")).unwrap();
    s.ok(&other, &["worktree", "add", "-q", "-b", "side", "../two/side"]);
    let other_config = std::fs::read(other.join(".git/config")).unwrap();
    let ours = work.join(".git/worktrees/side");
    let flip = {
        let (ours, theirs) = (ours.clone(), other.join(".git/worktrees/side"));
        move |step: &str| {
            if step == "opened" && !ours.with_extension("real").exists() {
                std::fs::rename(&ours, ours.with_extension("real")).unwrap();
                std::os::unix::fs::symlink(&theirs, &ours).unwrap();
            }
        }
    };
    BETWEEN.with(|b| *b.borrow_mut() = Some(Box::new(flip)));
    assert!(set_upstream(&linked, "side", "origin").is_err());
    BETWEEN.with(|b| *b.borrow_mut() = None);
    std::fs::remove_file(&ours).unwrap();
    std::fs::rename(ours.with_extension("real"), &ours).unwrap();
    assert_eq!(std::fs::read(other.join(".git/config")).unwrap(), other_config);
    assert!(std::fs::symlink_metadata(other.join(".git/config.lock")).is_err());
    assert_eq!(config(), before);
    // The config keeps its permissions, but never a setuid or setgid bit.
    use std::os::unix::fs::PermissionsExt;
    std::fs::set_permissions(work.join(".git/config"), std::fs::Permissions::from_mode(0o4600)).unwrap();
    set_upstream(&path, "fresh", "origin").unwrap();
    assert_eq!(std::fs::metadata(work.join(".git/config")).unwrap().permissions().mode() & 0o7777, 0o600);
    let after = config();
    assert_eq!(after.strip_prefix(before.as_str()), Some("[branch \"fresh\"]\n\tremote = origin\n\tmerge = refs/heads/fresh\n"), "{after}");
    s.ok(&work, &["push", "-q", "origin", "refs/heads/fresh:refs/heads/fresh"]);
    assert_eq!(s.ok(&work, &["rev-parse", "--abbrev-ref", "fresh@{upstream}"]), "origin/fresh");
}

/// The clone command keeps the pinned settings, reaches only https and ssh, puts the address
/// after `--`, and goes only into an empty folder.
#[test]
fn a_clone_goes_only_into_an_empty_folder_with_the_address_after_dashes() {
    let scratch = std::env::temp_dir().join(format!("coop-gui-clone-cmd-{}", std::process::id()));
    let into = scratch.join("app");
    std::fs::create_dir_all(&into).unwrap();
    let cmd = clone("git@h:team/app.git", &into).unwrap();
    let args: Vec<_> = cmd.get_args().map(|a| a.to_string_lossy().into_owned()).collect();
    let dashes = args.iter().position(|a| a == "--").expect("the address follows --");
    assert_eq!(args[dashes + 1..], ["git@h:team/app.git".to_string(), into.to_string_lossy().into_owned()]);
    assert!(args.contains(&"--no-recurse-submodules".to_string()));
    let env = |k: &str| cmd.get_envs().find(|(key, _)| *key == k).and_then(|(_, v)| v).map(|v| v.to_string_lossy().into_owned());
    assert_eq!(env("GIT_ALLOW_PROTOCOL").as_deref(), Some("https:ssh"));
    assert!(env("GIT_CONFIG_COUNT").is_some(), "the pinned settings hold");
    assert!(clone("-oops", &into).is_err());
    std::fs::write(into.join("readme"), "x").unwrap();
    assert!(clone("git@h:team/app.git", &into).is_err(), "a folder with files is never cloned into");
    std::fs::remove_dir_all(&scratch).unwrap();
}
