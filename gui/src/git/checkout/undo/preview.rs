//! Inspect a receipt without restoring it. Only the selected file's diff is
//! read for display. A moved branch or a newer edit can block Restore alone.
use super::*;

fn object_id(value: &str) -> bool {
    matches!(value.len(), 40 | 64) && value.bytes().all(|b| b.is_ascii_hexdigit())
}

impl Undo {
    pub fn preview(&self, dir: &str, index: usize) -> Result<String> {
        let info = self.info.as_ref();
        ensure!(
            info.project == fs::canonicalize(dir)? && !expired(info.at) && receipt(&self.folder)? == *info,
            "This discard is no longer available."
        );
        let (file, after) = info.files.get(index).context(STALE)?;
        ensure!(safe_path(&file.path) && file.selectable(), "Invalid saved path.");
        if info.hunk_line.is_some() {
            let hunk = read_hunk(&self.folder, info)?;
            if !hunk.preview.is_empty() {
                return Ok(hunk.preview);
            }
            return legacy_hunk(dir, info, file, after, |text| hunk.work.restore(text));
        }

        let work = self.folder.join("files");
        if file.status == "??" {
            return super::super::preview(work.to_str().context(STALE)?, file);
        }
        let saved = File::open(&work)?;
        ensure!(fingerprint(&saved, &file.path, &file.status).ok() == file.fingerprint, "The saved file changed.");
        if info.partial.contains_key(&file.path) {
            return legacy_hunk(dir, info, file, after, |_| Ok(String::from_utf8(contents(&saved, &file.path)?.0)?));
        }

        // The saved working file may differ from both the commit and the
        // staged version. Rebuild the old index only in the disposable view.
        let view = op_view(dir)?;
        ensure!(object_id(&info.head), "Invalid saved commit.");
        let objects = view.dir.join("preview-objects");
        fs::create_dir(&objects)?;
        let command = |args: &[&str]| {
            let mut cmd = local(&view, args);
            cmd.current_dir(&work)
                .env("GIT_WORK_TREE", &work)
                .env("GIT_INDEX_FILE", view.dir.join("preview-index"))
                .env("GIT_OBJECT_DIRECTORY", &objects)
                .env("GIT_ALTERNATE_OBJECT_DIRECTORIES", view.repo.common.join("objects"));
            cmd
        };
        output(command(&["read-tree", &info.head])).context("The original commit is unavailable.")?;
        if !file.status.starts_with(' ') {
            let patch = self.folder.join("staged.patch");
            ensure!(digest(&patch)? == info.patch, "The saved patch changed.");
            let mut apply = command(&["apply", "--cached", "--binary", "--whitespace=nowarn"]);
            apply.arg(patch);
            output(apply).context("Could not reconstruct the saved staging area.")?;
        }
        tracked_preview(file, &info.head, |args| Ok(command(args)))
    }
}

// Earlier receipts kept only the reverse edit or the whole previous file.
// Compare against the exact remaining bytes, never against a subsequent edit.
fn legacy_hunk(
    dir: &str,
    info: &Receipt,
    file: &Change,
    after: &[u8; 32],
    restore: impl FnOnce(String) -> Result<String>,
) -> Result<String> {
    // A discarded last hunk leaves the index blob on disk. Its object ID
    // still identifies the right lines even if HEAD or the file has moved.
    let current = contents(&File::open(dir)?, &file.path).ok().filter(|(data, mode)| file_digest(data, *mode) == *after);
    let data = if let Some((data, _)) = current {
        data
    } else {
        let blob = info.partial.get(&file.path).and_then(|s| s.split_whitespace().nth(1)).context(STALE)?;
        ensure!(object_id(blob), "Invalid saved blob.");
        let data = hunks::blob(dir, blob).context("The saved version is unavailable for this older discard.")?.into_bytes();
        ensure!(
            [0o100644, 0o100755].iter().any(|&mode| file_digest(&data, mode) == *after),
            "The file changed since this older discard. Its exact lines are unavailable."
        );
        data
    };
    let view = op_view(dir)?;
    fs::write(view.dir.join("remaining"), &data)?;
    fs::write(view.dir.join("discarded"), restore(String::from_utf8(data)?)?)?;
    let mut cmd = local(&view, PATCH_ARGS);
    cmd.current_dir(&view.dir).args(["--no-index", "--", "remaining", "discarded"]);
    let mut text = String::new();
    append_section(&mut text, "Discarded changes", &read_patch(cmd, PREVIEW)?);
    Ok(text)
}
