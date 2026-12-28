//! A Markdown document as it reads: a skill's instructions, and a file an agent left with a task.

use gpui::{Context, Div, FontWeight, Stateful, div, prelude::*, px, relative};

use crate::theme;
use crate::ui::*;

/// Where a page is drawn: two pages never share their fields.
pub const SKILL: usize = 1;
const FILE: usize = 2;
/// A changed Markdown file shown rendered in a diff: this and the file's place in the list
/// times `CHANGED_APART`. A page's blocks take ids after its place, a thousandth of a place
/// each, so the places are that far apart: two files' blocks never share one.
pub const CHANGED: usize = 16;
pub const CHANGED_APART: usize = 1024;

/// The largest file the reader opens. A longer one goes to Quick Look.
const MOST: u64 = 512 * 1024;

/// The file the reader shows.
pub struct Reading {
    path: String,
    text: String,
}

/// Text read to the end, or `None` for a file that is too long or is not text.
fn read(path: &str) -> Option<String> {
    use std::io::Read;
    let mut bytes = Vec::new();
    std::fs::File::open(path).ok()?.take(MOST + 1).read_to_end(&mut bytes).ok()?;
    (bytes.len() as u64 <= MOST).then(|| String::from_utf8(bytes).ok()).flatten()
}

pub fn is_markdown(path: &str) -> bool {
    let name = path.to_lowercase();
    name.ends_with(".md") || name.ends_with(".markdown")
}

/// Fences that a conversation turns into questions and buttons are only text in a document.
pub(super) fn plain(text: &str) -> String {
    let mut out = String::with_capacity(text.len());
    for line in text.split_inclusive('\n') {
        let t = line.trim_start();
        let word = t.trim_start_matches(['`', '~']);
        let live = word.len() + 3 <= t.len() && word.split_whitespace().next().is_some_and(|w| ["ask", "actions", "review"].iter().any(|l| w.eq_ignore_ascii_case(l)));
        match live {
            true => {
                out.push_str(&line[..line.len() - word.len()]);
                out.push_str("text\n");
            }
            false => out.push_str(line),
        }
    }
    out
}

/// A file that is not Markdown as one code block, whose fence is longer than any in the text.
fn as_code(path: &str, text: &str) -> String {
    let fence = crate::markdown::code_fence(text);
    let kind = path.rsplit('/').next().and_then(|n| n.rsplit_once('.')).map(|(_, k)| k).filter(|k| k.chars().all(|c| c.is_ascii_alphanumeric())).unwrap_or("");
    format!("{fence}{kind}\n{}\n{fence}\n", text.trim_end())
}

/// Links lead from the document's folder. Pictures must stay within the checkout
/// when known, otherwise within that same folder.
pub fn page(shell: &Shell, place: usize, text: &str, dir: &str, checkout: Option<&str>, cx: &mut Context<Shell>) -> Div {
    use std::hash::{Hash, Hasher};
    let text = plain(super::tasks::front_matter(text).1);
    let mut hash = std::collections::hash_map::DefaultHasher::new();
    (&text, dir, checkout).hash(&mut hash);
    let (key, version) = ((DOC_READERS, place), hash.finish());
    let blocks = shell.blocks_in(key, version, &text, dir, checkout);
    super::tasks::rich_view(shell, (key, version), &blocks, checkout.unwrap_or(dir), None, None, false, None, cx)
}

impl Shell {
    /// Opens a Markdown file over the window. One that cannot be shown so goes to Quick Look.
    pub fn read_document(&mut self, path: &str, cx: &mut Context<Self>) {
        match read(path) {
            Some(text) => {
                self.document = Some(Reading { path: path.to_string(), text });
                self.scrolls.borrow_mut().remove("document-page");
                self.sheet = Some(Sheet::Document);
                cx.notify();
            }
            None => self.quick_look(path, cx),
        }
    }

    /// Opens a settings file whose values the review does not list, as plain text in a code block.
    /// An agent wrote it, so it never opens with another program: Finder shows one that is no text.
    pub fn read_private(&mut self, path: &str, cx: &mut Context<Self>) {
        match read(path) {
            Some(text) => {
                self.document = Some(Reading { path: path.to_string(), text });
                self.scrolls.borrow_mut().remove("document-page");
                self.sheet = Some(Sheet::Document);
                cx.notify();
            }
            None => self.reveal(path, cx),
        }
    }

    pub(crate) fn document_card(&self, cx: &mut Context<Self>) -> Stateful<Div> {
        let card = div().id("document-card").occlude();
        let Some(of) = &self.document else { return card };
        let (dir, name) = of.path.rsplit_once('/').unwrap_or(("", &of.path));
        let (path, folder, file) = (of.path.clone(), dir.to_string(), name.to_string());
        let head = div()
            .flex_none()
            .pl(px(theme::SPACE_24))
            .pr(px(theme::SPACE_16))
            .py(px(theme::SPACE_12))
            .flex()
            .items_center()
            .gap(px(theme::SPACE_8))
            .border_b_1()
            .border_color(theme::rule())
            .child(div().flex_1().min_w_0().type_lg().font_weight(FontWeight::SEMIBOLD).text_color(theme::text()).clipped(name.to_string()))
            .child(icon_button("document-edit", Glyph::Edit, "Opens the file in your editor").on_click(cx.listener(move |this, _, _, cx| this.open_file(&folder, &file, 1, cx))))
            .child(icon_button("document-reveal", Glyph::Folder, "Shows the file in Finder").on_click(cx.listener(move |this, _, _, cx| this.reveal(&path, cx))))
            .child(Self::close_sheet_button(cx));
        let page = match of.text.trim().is_empty() {
            true => div().type_base().text_color(theme::muted()).child("This file is empty"),
            false if is_markdown(&of.path) => page(self, FILE, &of.text, dir, None, cx),
            false => page(self, FILE, &as_code(&of.path, &of.text), "", None, cx),
        };
        let body = div()
            .id("document-page")
            .flex_1()
            .min_h_0()
            .overflow_y_scroll()
            .px(px(theme::SPACE_32))
            .py(px(theme::SPACE_24))
            .child(page)
            .scrolled(&self.scroll("document-page"));
        card.w(relative(0.86)).max_w(px(920.)).h(relative(0.88)).child(super::super::ui::sheet(920.).w_full().h_full().p(px(0.)).flex().flex_col().overflow_hidden().child(head).child(body))
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn a_document_never_grows_buttons_or_questions() {
        let text = plain("# A\n```actions\nrun 1\n```\n~~~ Ask\nWhich?\n~~~\n```rust\nask\n```\nask me\n");
        assert_eq!(text, "# A\n```text\nrun 1\n```\n~~~text\nWhich?\n~~~\n```rust\nask\n```\nask me\n");
        let live = |b: &crate::markdown::Block| matches!(b, crate::markdown::Block::Ask { .. } | crate::markdown::Block::Actions(_) | crate::markdown::Block::Review(_));
        assert!(!crate::markdown::parse(&text, None).iter().any(live));
    }

    #[test]
    fn a_settings_file_stays_one_code_block() {
        let made = as_code("/a/config.toml", "x = 1\n````\n[link](http://a)\n");
        assert_eq!(made, "`````toml\nx = 1\n````\n[link](http://a)\n`````\n");
        assert_eq!(as_code("/a/.migrated", "x"), "```migrated\nx\n```\n");
    }

    #[test]
    fn a_long_or_binary_file_is_not_read_as_text() {
        let dir = std::env::temp_dir().join(format!("coop-gui-document-{}", std::process::id()));
        std::fs::create_dir_all(&dir).unwrap();
        let at = |name: &str, data: &[u8]| {
            std::fs::write(dir.join(name), data).unwrap();
            read(&dir.join(name).to_string_lossy())
        };
        assert_eq!(at("a.md", b"# A").as_deref(), Some("# A"));
        assert_eq!(at("b.md", &[0xff, 0xfe]), None);
        assert_eq!(at("c.md", &vec![b'a'; MOST as usize + 1]), None);
        std::fs::remove_dir_all(&dir).unwrap();
    }
}
