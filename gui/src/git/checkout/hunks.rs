//! Both diffs share the index. Reverse staged edits and forward working
//! edits therefore have exact positions in the same image, even when an
//! earlier unselected hunk shifts every line that follows it.
use super::*;
use std::collections::{BTreeMap, BTreeSet};

pub type Selection = BTreeMap<usize, Pick>;

#[derive(Clone, Debug, PartialEq, Eq)]
pub enum Pick {
    File,
    Hunks { digest: [u8; 32], ids: BTreeSet<usize> },
}

pub fn digest(file: &Change, text: &str) -> Option<[u8; 32]> {
    (matches!(file.status.as_str(), " M" | "M " | "MM")
        && file.selectable()
        && !text.contains('\u{fffd}')
        && !text.lines().any(|l| l == "Preview truncated" || l.starts_with("old mode ") || l.starts_with("Binary files "))
        && text.lines().any(|l| l.starts_with("@@ ")))
    .then(|| Sha256::digest(text.as_bytes()).into())
}

const OVERLAP: &str = "These staged and working changes overlap. Select both hunks together.";
const UNSUPPORTED: &str = "Cannot separate this file safely. Select the whole file instead.";

struct Edit {
    at: usize,
    staged: bool,
    chosen: bool,
    old: String,
    new: String,
}

// Parse the original bytes, never the tab-expanded rows used for display.
fn edits(text: &str, ids: &BTreeSet<usize>) -> Result<Vec<Edit>> {
    let mut result = Vec::new();
    let (mut staged, mut inside, mut at, mut count) = (false, false, 0, 0);
    let mut active: Option<Edit> = None;
    let mut was_old = false;
    for line in text.split_inclusive('\n') {
        if line.starts_with("\\ No newline") {
            if let Some(e) = &mut active {
                let dst = if was_old { &mut e.old } else { &mut e.new };
                ensure!(dst.pop() == Some('\n'), "{UNSUPPORTED}");
            }
            continue;
        }
        if inside && (line.starts_with('+') || line.starts_with('-')) {
            let edit = active.get_or_insert_with(|| Edit {
                at,
                staged,
                chosen: ids.contains(&(count - 1)),
                old: String::new(),
                new: String::new(),
            });
            was_old = line.starts_with(if staged { '+' } else { '-' });
            if was_old {
                edit.old.push_str(&line[1..]);
                at += 1;
            } else {
                edit.new.push_str(&line[1..]);
            }
            continue;
        }
        result.extend(active.take());
        if line == "Staged\n" || line == "Working tree\n" {
            staged = line == "Staged\n";
            inside = false;
        } else if line.starts_with("@@ ") {
            let field = line.split_ascii_whitespace().nth(if staged { 2 } else { 1 }).context(UNSUPPORTED)?;
            let (start, len) = field[1..].split_once(',').unwrap_or((&field[1..], "1"));
            at = start.parse::<usize>()?.saturating_sub(usize::from(len != "0"));
            inside = true;
            count += 1;
        } else if inside && line.starts_with(' ') {
            at += 1;
        }
    }
    result.extend(active);
    ensure!(!ids.is_empty() && ids.iter().all(|&i| i < count), "{STALE}");
    result.sort_by_key(|e| e.at);
    Ok(result)
}

fn splice(index: &str, edits: &[Edit], take: impl Fn(&Edit) -> bool) -> Result<String> {
    let mut selected = edits.iter().filter(|e| take(e)).peekable();
    if selected.peek().is_none() {
        return Ok(index.to_owned());
    }
    let mut out = String::with_capacity(index.len());
    let mut lines = index.split_inclusive('\n');
    let mut next = 0;
    let mut last = None;
    for e in selected {
        ensure!(e.at >= next && last != Some(e.at), "{OVERLAP}");
        // An edit removing the last newline cannot be joined with a
        // separate insertion after it without changing both edits.
        ensure!(out.is_empty() || out.ends_with('\n'), "{OVERLAP}");
        for _ in next..e.at {
            out.push_str(lines.next().context(UNSUPPORTED)?);
        }
        next = e.at;
        for old in e.old.split_inclusive('\n') {
            ensure!(lines.next() == Some(old), "{UNSUPPORTED}");
            next += 1;
        }
        last = Some(e.at);
        out.push_str(&e.new);
    }
    ensure!(out.is_empty() || out.ends_with('\n') || lines.clone().next().is_none(), "{OVERLAP}");
    out.extend(lines);
    Ok(out)
}

pub(super) struct Image {
    // The commit, or the working file remaining after discard.
    pub target: String,
    pub index: String,
    pub mode: u32,
    pub undo: Option<Reverse>,
}

// One toolbar action removes one contiguous hunk. Store the changed middle
// of each affected image, with byte offsets into the verified remaining text.
#[derive(serde::Serialize, serde::Deserialize)]
pub(super) struct Reverse {
    pub line: usize,
    #[serde(default)]
    pub preview: String,
    pub work: Splice,
    pub index: Option<Splice>,
}

#[derive(serde::Serialize, serde::Deserialize)]
pub(super) struct Splice {
    start: usize,
    end: usize,
    original: String,
}

impl Splice {
    fn between(before: &str, after: &str) -> Self {
        let mut start = before.bytes().zip(after.bytes()).take_while(|(a, b)| a == b).count();
        start = before.floor_char_boundary(start);
        let tail = before[start..].bytes().rev().zip(after[start..].bytes().rev()).take_while(|(a, b)| a == b).count();
        let end = before.ceil_char_boundary(before.len() - tail);
        Self { start, end: after.len() - (before.len() - end), original: before[start..end].into() }
    }

    pub fn restore(&self, mut text: String) -> Result<String> {
        ensure!(text.get(self.start..self.end).is_some(), "{STALE}");
        text.replace_range(self.start..self.end, &self.original);
        Ok(text)
    }
}

pub(super) fn blob(dir: &str, spec: &str) -> Result<String> {
    let size = output(reader(dir, &["cat-file", "-s", spec])?)?;
    ensure!(std::str::from_utf8(&size)?.trim().parse::<u64>()? <= LIMIT, "{UNSUPPORTED}");
    Ok(String::from_utf8(output(reader(dir, &["cat-file", "blob", spec])?)?)?)
}

// Preserve only the selected patch. The reverse edit may contain just a
// few bytes within a line and the index or working file may later change.
fn selected_patch(text: &str, n: usize) -> Result<String> {
    let (start, _) = text.match_indices("\n@@ ").nth(n).context(STALE)?;
    let mut lines = text[..start].lines().rev();
    let header = lines.find(|l| l.starts_with("diff --git ")).context(STALE)?;
    let section = lines.next().context(STALE)?;
    let mut patch = format!("{section}\n{header}\n");
    let mut selected = text[start + 1..].split_inclusive('\n');
    patch.push_str(selected.next().context(STALE)?);
    patch.extend(selected.take_while(|line| !line.starts_with("@@ ") && *line != "Working tree\n"));
    Ok(patch)
}

pub(super) fn image(dir: &str, f: &Change, pick: &Pick, discard: bool) -> Result<Image> {
    let Pick::Hunks { digest: expected, ids } = pick else { bail!("{STALE}") };
    let patch = preview(dir, f)?;
    ensure!(digest(f, &patch).as_ref() == Some(expected), "{STALE}");
    let changes = edits(&patch, ids)?;
    let (work, mode) = contents(&File::open(dir)?, &f.path)?;
    let index = blob(dir, &format!(":0:{}", f.path))?;
    // Reject conversions (e.g. clean filters) that would change unreviewed bytes.
    ensure!(splice(&index, &changes, |e| !e.staged)?.as_bytes() == work, "{UNSUPPORTED}");
    ensure!(splice(&index, &changes, |e| e.staged)? == blob(dir, &format!("HEAD:{}", f.path))?, "{UNSUPPORTED}");
    // A commit starts from staging, undoing its unselected edits and
    // including the chosen working edits. Discard keeps the opposite set.
    let target = splice(&index, &changes, |e| if e.staged { e.chosen == discard } else { e.chosen != discard })?;
    let next = splice(&index, &changes, |e| e.chosen && e.staged == discard)?;
    let undo = if discard && ids.len() == 1 && mode & 0o7000 == 0 {
        let work = Splice::between(std::str::from_utf8(&work)?, &target);
        let line = 1 + target[..work.start].bytes().filter(|&b| b == b'\n').count();
        let preview = selected_patch(&patch, *ids.first().context(STALE)?)?;
        Some(Reverse { line, preview, work, index: (next != index).then(|| Splice::between(&index, &next)) })
    } else {
        None
    };
    Ok(Image { target, index: next, mode, undo })
}

pub(super) fn entry(view: &OpView, index: &Path, path: &str) -> Result<String> {
    let mut cmd = local(view, &["ls-files", "--stage", "-z", "--", path]);
    cmd.env("GIT_INDEX_FILE", index);
    let row = String::from_utf8(output(cmd)?)?;
    let (entry, name) = row.split_once('\t').context(STALE)?;
    ensure!(name == format!("{path}\0") && entry.ends_with(" 0"), "{STALE}");
    Ok(entry.to_owned())
}

pub(super) fn put(view: &OpView, index: &Path, path: &str, content: &str) -> Result<()> {
    let staged = entry(view, &view.repo.git_dir.join("index"), path)?;
    let mode = staged.split_whitespace().next().context(STALE)?;
    ensure!(matches!(mode, "100644" | "100755"), "{UNSUPPORTED}");
    let file = view.dir.join("selected-blob");
    fs::write(&file, content)?;
    let oid = String::from_utf8(output(local(view, &["hash-object", "-w", "--no-filters", file.to_str().context(STALE)?]))?)?;
    let mut update = local(view, &["update-index", "--cacheinfo", mode, oid.trim(), path]);
    update.env("GIT_INDEX_FILE", index);
    output(update)?;
    Ok(())
}
