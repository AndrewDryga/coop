//! What the message box offers while a file or a command is being named: `@` and part of a
//! file's name lists the project's files, `/` at the start of a message lists the agent's
//! commands and the project's skills. Everything here is text for a list: a pick puts a name in
//! the message and runs nothing.

use std::ops::Range;
use std::path::Path;

/// How many rows the list shows at once.
pub const ROWS: usize = 8;

/// How many matches are kept: the list scrolls through them.
const KEPT: usize = 50;

/// The longest file list read from one checkout.
const MOST_FILES: usize = 20_000;

#[derive(Clone, Copy, PartialEq, Debug)]
pub enum Kind {
    File,
    Command,
}

/// One row: what is shown, a quieter note beside it, and what a pick puts in the message
/// (a file's path from the checkout's folder, or a command's name).
#[derive(Clone, PartialEq, Debug)]
pub struct Item {
    pub label: String,
    pub note: String,
    pub value: String,
}

/// The name being typed at the caret: its kind, where it starts (at its `@` or `/`) and ends,
/// and the letters after the sign. A file's sign follows a space or starts a line; a command's
/// starts the message. A name ends at the first space.
pub fn typed(text: &str, caret: usize) -> Option<(Kind, Range<usize>, &str)> {
    let before = text.get(..caret)?;
    let start = before.rfind(char::is_whitespace).map_or(0, |at| at + before[at..].chars().next().map_or(1, char::len_utf8));
    let word = &before[start..];
    if let Some(name) = word.strip_prefix('@') {
        return Some((Kind::File, start..caret, name));
    }
    let name = word.strip_prefix('/')?;
    (text[..start].trim().is_empty() && !name.contains('/')).then_some((Kind::Command, start..caret, name))
}

/// How well `name` answers `typed`, lower first, or `None` when it does not: the start of the
/// file's own name, then a part of it, then a part of its path, then its letters in order.
fn rank(path: &str, typed: &str) -> Option<(u8, usize)> {
    // A folder is listed with its slash: its own name is the part before it.
    let path = path.strip_suffix('/').unwrap_or(path);
    if typed.is_empty() {
        return Some((0, path.matches('/').count()));
    }
    let path = path.to_lowercase();
    let name = path.rsplit('/').next().unwrap_or(&path);
    if name.starts_with(typed) {
        return Some((0, name.len()));
    }
    if let Some(at) = name.find(typed) {
        return Some((1, at + name.len()));
    }
    if let Some(at) = path.find(typed) {
        return Some((2, at + path.len()));
    }
    let mut chars = path.chars();
    typed.chars().all(|c| chars.any(|p| p == c)).then_some((3, path.len()))
}

/// The files and folders of `all` that answer `typed`, best first: the name, with the folder it
/// is in as the note, which tells two folders of one name apart. A folder ends in a slash.
pub fn files(all: &[String], typed: &str) -> Vec<Item> {
    let typed = typed.to_lowercase();
    let mut found: Vec<((u8, usize), &String)> = all.iter().filter_map(|path| Some((rank(path, &typed)?, path))).collect();
    if found.len() > KEPT {
        found.select_nth_unstable(KEPT);
        found.truncate(KEPT);
    }
    found.sort_unstable();
    found
        .into_iter()
        .map(|(_, path)| {
            let (inside, slash) = path.strip_suffix('/').map_or((path.as_str(), ""), |p| (p, "/"));
            let (folder, name) = inside.rsplit_once('/').unwrap_or(("", inside));
            Item { label: format!("{name}{slash}"), note: folder.to_string(), value: path.clone() }
        })
        .collect()
}

/// The commands of `all` (name and what it does) that answer `typed`, best first.
pub fn commands(all: &[(String, String)], typed: &str) -> Vec<Item> {
    let typed = typed.to_lowercase();
    let mut found: Vec<((u8, usize), &(String, String))> = all.iter().filter_map(|c| Some((rank(&c.0, &typed)?, c))).collect();
    found.sort_by(|a, b| a.0.cmp(&b.0).then_with(|| a.1.0.cmp(&b.1.0)));
    found.into_iter().take(KEPT).map(|(_, (name, does))| Item { label: format!("/{name}"), note: does.clone(), value: name.clone() }).collect()
}

/// The files Git knows in `dir` or would add: tracked ones and new ones it does not ignore, as
/// paths from `dir`. Read off the main thread.
pub fn list_files(dir: &str) -> Vec<String> {
    let Ok(cmd) = crate::git::reader(dir, &["ls-files", "-z", "--cached", "--others", "--exclude-standard"]) else { return Vec::new() };
    let Ok(out) = crate::git::output_within(cmd, std::time::Duration::from_secs(10)) else { return Vec::new() };
    if !out.status.success() {
        return Vec::new();
    }
    let files: Vec<String> =
        out.stdout.split(|b| *b == 0).filter_map(|path| std::str::from_utf8(path).ok()).filter(|p| !p.is_empty()).take(MOST_FILES).map(str::to_string).collect();
    with_folders(files)
}

/// `files` with every folder that holds one of them, each once and ending in a slash, in order.
/// Only folders of listed files are offered, so an ignored folder is not.
pub fn with_folders(mut files: Vec<String>) -> Vec<String> {
    let mut folders = std::collections::BTreeSet::new();
    for file in &files {
        let mut at = file.as_str();
        while let Some((folder, _)) = at.rsplit_once('/') {
            if !folders.insert(format!("{folder}/")) {
                break;
            }
            at = folder;
        }
    }
    files.extend(folders);
    files.sort();
    files.dedup();
    files
}

/// The project's skills, as commands: each folder of `.agent/skills` (or `.claude/skills`) with a
/// SKILL.md, under the `name` and `description` its first lines give. Only a real file inside
/// `dir` is read, and at most its first lines.
pub fn skills(dir: &str) -> Vec<(String, String)> {
    let root = Path::new(dir);
    let Ok(real_root) = root.canonicalize() else { return Vec::new() };
    let mut out: Vec<(String, String)> = Vec::new();
    for folder in [".agent/skills", ".claude/skills"] {
        let Ok(entries) = std::fs::read_dir(root.join(folder)) else { continue };
        for entry in entries.flatten().take(200) {
            let file = entry.path().join("SKILL.md");
            let Ok(real) = file.canonicalize() else { continue };
            if !real.starts_with(&real_root) || !real.is_file() {
                continue;
            }
            let Some(text) = head(&real) else { continue };
            let (name, does) = front_matter(&text);
            let name = name.unwrap_or_else(|| entry.file_name().to_string_lossy().into_owned());
            if plain_name(&name) && !out.iter().any(|(have, _)| *have == name) {
                out.push((name, does.unwrap_or_default()));
            }
        }
    }
    out.sort();
    out
}

/// A name a pick may put in a message after `/`: letters, digits, `-`, `_`, `:` and `.`.
pub fn plain_name(name: &str) -> bool {
    !name.is_empty() && name.len() <= 64 && name.chars().all(|c| c.is_alphanumeric() || "-_:.".contains(c))
}

fn head(file: &Path) -> Option<String> {
    use std::io::Read;
    let mut text = String::new();
    std::fs::File::open(file).ok()?.take(4096).read_to_string(&mut text).ok().map(|_| text).or_else(|| {
        // The first 4096 bytes may end inside a character: read them as far as they are text.
        let mut bytes = Vec::new();
        std::fs::File::open(file).ok()?.take(4096).read_to_end(&mut bytes).ok()?;
        Some(String::from_utf8_lossy(&bytes).into_owned())
    })
}

/// The `name:` and `description:` of a file that starts with a `---` block, the description as
/// its first sentence on one line.
fn front_matter(text: &str) -> (Option<String>, Option<String>) {
    let mut lines = text.lines();
    if lines.next().map(str::trim) != Some("---") {
        return (None, None);
    }
    let (mut name, mut does) = (None, None);
    for line in lines {
        if line.trim() == "---" {
            break;
        }
        let value = |key: &str| line.strip_prefix(key).map(|v| v.trim().trim_matches(['"', '\'']).to_string()).filter(|v| !v.is_empty());
        if let Some(v) = value("name:") {
            name = Some(v);
        } else if let Some(v) = value("description:") {
            does = Some(one_line(&v));
        }
    }
    (name, does)
}

/// A description as the list shows it: one line of plain text, cut at its first sentence.
pub fn one_line(text: &str) -> String {
    let flat: String = text.chars().map(|c| if c.is_control() { ' ' } else { c }).collect();
    let flat = flat.split_whitespace().collect::<Vec<_>>().join(" ");
    let end = flat.find(". ").map_or(flat.len(), |at| at + 1);
    flat[..end].chars().take(120).collect()
}

/// The first row shown so the picked one is in view, given the first shown before.
pub fn window(first: usize, pick: usize) -> usize {
    if pick < first {
        pick
    } else if pick >= first + ROWS {
        pick + 1 - ROWS
    } else {
        first
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn a_name_is_typed_after_its_sign() {
        assert_eq!(typed("see @src/ma", 11), Some((Kind::File, 4..11, "src/ma")));
        assert_eq!(typed("@", 1), Some((Kind::File, 0..1, "")));
        assert_eq!(typed("line\n@a", 7), Some((Kind::File, 5..7, "a")));
        assert_eq!(typed("/sw", 3), Some((Kind::Command, 0..3, "sw")));
        assert_eq!(typed("  /", 3), Some((Kind::Command, 2..3, "")));
    }

    #[test]
    fn other_text_names_nothing() {
        assert_eq!(typed("mail me@host", 12), None);
        assert_eq!(typed("[@shot.png] ", 12), None);
        assert_eq!(typed("[@shot.png]", 11), None);
        assert_eq!(typed("run /sweep", 10), None);
        assert_eq!(typed("/usr/bin", 8), None);
        assert_eq!(typed("@a b", 4), None);
        assert_eq!(typed("é@", 9), None);
    }

    #[test]
    fn files_are_ranked_by_their_own_name_first() {
        let all: Vec<String> = ["docs/main.md", "src/main.rs", "src/domain/mod.rs", "Makefile"].map(String::from).into();
        let got: Vec<String> = files(&all, "main").into_iter().map(|i| i.value).collect();
        assert_eq!(got, ["docs/main.md", "src/main.rs", "src/domain/mod.rs"]);
        assert_eq!(files(&all, "smr")[0].value, "src/main.rs");
        assert_eq!(files(&all, "")[0].value, "Makefile");
        assert!(files(&all, "zzz").is_empty());
        let row = &files(&all, "mod")[0];
        assert_eq!((row.label.as_str(), row.note.as_str()), ("mod.rs", "src/domain"));
    }

    #[test]
    fn the_best_files_keep_their_order_past_the_cutoff() {
        let paths: Vec<_> = (0..100).rev().map(|i| format!("src/Édit{i:02}.rs")).collect();
        let names: Vec<_> = files(&paths, "ÉD").into_iter().map(|item| item.value).collect();
        assert_eq!(names, paths.iter().rev().take(KEPT).cloned().collect::<Vec<_>>());
    }

    #[test]
    fn folders_are_listed_with_their_files() {
        let all = with_folders(["a b/x.rs", "gui/src/views/tasks.rs", "gui/src/ui.rs", "web/views/index.html", "top.md"].map(String::from).to_vec());
        assert_eq!(all.iter().filter(|p| p.ends_with('/')).collect::<Vec<_>>(), ["a b/", "gui/", "gui/src/", "gui/src/views/", "web/", "web/views/"]);
        // Two folders of one name come first, told apart by the folder each is in.
        let found: Vec<(String, String, String)> = files(&all, "views").into_iter().take(2).map(|i| (i.label, i.note, i.value)).collect();
        assert_eq!(
            found,
            [("views/".into(), "gui/src".into(), "gui/src/views/".into()), ("views/".into(), "web".into(), "web/views/".into())]
        );
        assert_eq!(files(&all, "a b").first().map(|i| i.value.as_str()), Some("a b/"));
        // A file still wins on its own name.
        assert_eq!(files(&all, "ui").first().map(|i| i.value.as_str()), Some("gui/src/ui.rs"));
    }

    #[test]
    fn commands_are_listed_with_their_sign() {
        let all = vec![("sweep".to_string(), "Drain the queue.".to_string()), ("spec".to_string(), String::new())];
        let got = commands(&all, "s");
        assert_eq!(got.iter().map(|i| i.label.as_str()).collect::<Vec<_>>(), ["/spec", "/sweep"]);
        assert_eq!(got[1].value, "sweep");
    }

    #[test]
    fn a_skill_is_read_from_its_first_lines() {
        let text = "---\nname: sweep\ndescription: \"Drain the queue. Then stop.\"\n---\n# body\nname: not-this\n";
        assert_eq!(front_matter(text), (Some("sweep".into()), Some("Drain the queue.".into())));
        assert_eq!(front_matter("# no block\nname: x\n"), (None, None));
        assert_eq!(one_line("a\u{1b}[31m b\n c"), "a [31m b c");
        assert!(plain_name("codex:rescue") && !plain_name("a b") && !plain_name("") && !plain_name("x](y"));
    }

    #[test]
    fn the_list_follows_the_picked_row() {
        assert_eq!((window(0, 3), window(0, ROWS), window(5, 2), window(2, 2 + ROWS - 1)), (0, 1, 2, 2));
    }
}
