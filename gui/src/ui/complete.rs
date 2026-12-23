//! The list over a message box while a file (`@`) or a command (`/`) is being named.

use std::time::Instant;

use super::*;
use crate::suggest::{self, Item, Kind};

/// How long a checkout's list of files or skills is used before it is read again.
const FRESH: Duration = Duration::from_secs(20);

/// The list open over one message box.
pub struct Open {
    pub slot: u8,
    pub kind: Kind,
    /// The name being typed, from its sign to the caret.
    range: std::ops::Range<usize>,
    pub rows: Vec<Item>,
    pub pick: usize,
    /// The first row shown.
    pub first: usize,
}

/// What each checkout's files and skills were when last read.
#[derive(Default)]
pub struct Listed {
    files: HashMap<String, (Instant, Arc<Vec<String>>)>,
    skills: HashMap<String, (Instant, Arc<Vec<(String, String)>>)>,
    reading: std::collections::HashSet<String>,
    /// A name closed with Escape stays closed while it is typed on: the box and where it starts.
    closed: Option<(u8, usize)>,
}

impl Shell {
    fn composer_thread(&self, slot: u8) -> Option<Arc<crate::acp::Thread>> {
        match slot {
            1 => self.project_threads.get(self.agent_open.as_ref()?).cloned(),
            2 => match &self.landing {
                Some(Landing::Fork { project, name }) => self.fork_thread(project, name),
                _ => None,
            },
            _ => self.open_thread(),
        }
    }

    fn close_suggest(&mut self, cx: &mut Context<Self>) {
        if let Some(open) = self.suggest.take() {
            self.composer_parts(open.slot).0.update(cx, |field, _| field.set_picking(false));
            cx.notify();
        }
    }

    /// Opens the list for what stands at the caret, as typing its sign does.
    pub(crate) fn suggest_open(&mut self, slot: u8, cx: &mut Context<Self>) {
        self.suggest_read(slot, true, cx)
    }

    /// Reads what is being typed in a message box and opens, updates or closes its list.
    pub(crate) fn suggest_typed(&mut self, slot: u8, cx: &mut Context<Self>) {
        self.suggest_read(slot, false, cx)
    }

    fn suggest_read(&mut self, slot: u8, opening: bool, cx: &mut Context<Self>) {
        let field = self.composer_parts(slot).0;
        let (text, caret, selecting, typed) = {
            let field = field.read(cx);
            (field.content.clone(), field.caret(), field.has_selection(), field.just_typed())
        };
        let open_here = self.suggest.as_ref().is_some_and(|s| s.slot == slot);
        let named = if selecting { None } else { suggest::typed(&text, caret) };
        let Some((kind, range, name)) = named else {
            if self.listed.closed.is_some_and(|(at, _)| at == slot) {
                self.listed.closed = None;
            }
            if open_here {
                self.close_suggest(cx);
            }
            return;
        };
        // A list opens as its sign is typed, never because a draft with a sign in it came back.
        if self.listed.closed == Some((slot, range.start)) || (!open_here && !typed && !opening) {
            return;
        }
        self.listed.closed = None;
        let rows = match kind {
            Kind::File => suggest::files(&self.suggest_files(slot, cx), name),
            Kind::Command => suggest::commands(&self.suggest_commands(slot), name),
        };
        if rows.is_empty() {
            return self.close_suggest(cx);
        }
        let (pick, first) = match &self.suggest {
            Some(was) if was.slot == slot && was.kind == kind && was.range.start == range.start && was.rows == rows => (was.pick, was.first),
            _ => (0, 0),
        };
        if !open_here {
            self.close_suggest(cx);
        }
        field.update(cx, |field, _| field.set_picking(true));
        self.suggest = Some(Open { slot, kind, range, rows, pick, first });
        cx.notify();
    }

    /// The files of the checkout a box writes to. A list not read yet, or an old one, is read
    /// off the main thread; the box's list is drawn again when it arrives.
    fn suggest_files(&mut self, slot: u8, cx: &mut Context<Self>) -> Arc<Vec<String>> {
        if self.mode == Mode::Demo {
            return Arc::new(suggest::with_folders(DEMO_FILES.iter().map(|f| f.to_string()).collect()));
        }
        let Some((dir, _)) = self.message_folder(slot) else { return Arc::default() };
        let have = self.listed.files.get(&dir).cloned();
        if have.as_ref().is_none_or(|(at, _)| at.elapsed() > FRESH) && self.listed.reading.insert(dir.clone()) {
            cx.spawn(async move |this, cx| {
                let read = dir.clone();
                let files = cx.background_executor().spawn(async move { suggest::list_files(&read) }).await;
                let _ = this.update(cx, |this: &mut Shell, cx| {
                    this.listed.reading.remove(&dir);
                    this.listed.files.insert(dir, (Instant::now(), Arc::new(files)));
                    this.suggest_typed(slot, cx);
                });
            })
            .detach();
        }
        have.map(|(_, files)| files).unwrap_or_default()
    }

    /// The commands a box offers: what its agent says it takes, then the project's skills the
    /// agent did not name.
    fn suggest_commands(&mut self, slot: u8) -> Vec<(String, String)> {
        if self.mode == Mode::Demo {
            return DEMO_COMMANDS.iter().map(|(name, does)| (name.to_string(), does.to_string())).collect();
        }
        let mut all: Vec<(String, String)> = self.composer_thread(slot).map(|t| t.commands().as_ref().clone()).unwrap_or_default();
        if let Some((dir, _)) = self.message_folder(slot) {
            let skills = match self.listed.skills.get(&dir) {
                Some((at, skills)) if at.elapsed() <= FRESH => skills.clone(),
                _ => {
                    let skills = Arc::new(suggest::skills(&dir));
                    self.listed.skills.insert(dir, (Instant::now(), skills.clone()));
                    skills
                }
            };
            for skill in skills.iter() {
                if !all.iter().any(|(name, _)| *name == skill.0) {
                    all.push(skill.clone());
                }
            }
        }
        all
    }

    /// Up, Down, Return, Tab and Escape in a message box whose list is open.
    pub(crate) fn suggest_nudge(&mut self, slot: u8, nudge: crate::input::Nudge, cx: &mut Context<Self>) {
        use crate::input::Nudge;
        let Some(open) = self.suggest.as_mut().filter(|s| s.slot == slot) else { return };
        let count = open.rows.len();
        match nudge {
            Nudge::Down => open.pick = (open.pick + 1) % count,
            Nudge::Up => open.pick = (open.pick + count - 1) % count,
            Nudge::Pick => {
                let pick = open.pick;
                return self.suggest_take(slot, pick, cx);
            }
            Nudge::Dismiss => {
                self.listed.closed = Some((slot, open.range.start));
                return self.close_suggest(cx);
            }
            Nudge::Escape | Nudge::BackspaceEmpty => return,
        }
        open.first = suggest::window(open.first, open.pick);
        cx.notify();
    }

    /// Puts a row's name in the message in place of what was typed: a file as its tag, a
    /// command as `/name`.
    pub(crate) fn suggest_take(&mut self, slot: u8, row: usize, cx: &mut Context<Self>) {
        let Some(open) = self.suggest.take().filter(|s| s.slot == slot) else { return };
        let field = self.composer_parts(slot).0;
        field.update(cx, |field, cx| {
            field.set_picking(false);
            field.select(open.range.clone(), cx);
        });
        let Some(item) = open.rows.get(row) else { return cx.notify() };
        match open.kind {
            Kind::Command => field.update(cx, |field, cx| field.insert(&format!("/{} ", item.value), cx)),
            Kind::File => {
                let dir = self.message_folder(slot).map(|f| f.0).unwrap_or_default();
                if item.value.ends_with('/') {
                    self.attach_folder(&dir, &item.value, slot, cx);
                } else {
                    self.attach_files(vec![std::path::Path::new(&dir).join(&item.value)], slot, cx);
                }
                // A file that could not be named leaves what was typed as it was.
                field.update(cx, |field, cx| {
                    if field.has_selection() {
                        let end = field.caret().max(open.range.end);
                        field.select(end..end, cx);
                    }
                });
            }
        }
        cx.notify();
    }
}

/// The list over the message box of `slot`, when one is open: at most `suggest::ROWS` rows, the
/// picked one filled, and under them how many there are and the keys.
pub fn suggest_list(shell: &Shell, slot: u8, cx: &mut Context<Shell>) -> Option<gpui::AnyElement> {
    let open = shell.suggest.as_ref().filter(|s| s.slot == slot)?;
    let glyph = |item: &suggest::Item| match open.kind {
        Kind::File if item.value.ends_with('/') => Glyph::Folder,
        Kind::File => Glyph::File,
        Kind::Command => Glyph::Console,
    };
    let rows = open.rows.iter().enumerate().skip(open.first).take(suggest::ROWS).map(|(i, item)| {
        div()
            .id(("suggest-row", i))
            .h(px(theme::ROW_MENU))
            .px(px(theme::SPACE_8))
            .flex()
            .flex_none()
            .items_center()
            .gap(px(theme::SPACE_8))
            .rounded(px(theme::RADIUS_6))
            .type_md()
            .text_color(theme::text())
            .cursor_pointer()
            .when(i == open.pick, |d| d.bg(theme::wash_control_hover()))
            .hover(|s| s.bg(theme::wash_control_hover()))
            .child(div().flex_none().child(icon(glyph(item), theme::ICON_SM, theme::muted())))
            .child(div().flex_none().max_w(gpui::relative(0.6)).clipped(item.label.clone()))
            .child(div().flex_1().min_w_0().type_sm().text_color(theme::muted()).clipped(item.note.clone()))
            // keys: Up and Down choose a suggestion, Return or Tab takes it
            .on_click(cx.listener(move |this, _, window, cx| {
                this.suggest_take(slot, i, cx);
                let field = this.composer_parts(slot).0;
                window.focus(&field.read(cx).focus_handle(cx), cx);
            }))
    });
    let count = open.rows.len();
    let folders = open.kind == Kind::File && open.rows.iter().any(|r| r.value.ends_with('/'));
    // Which rows are in view, when not all of them are.
    let place = (count > suggest::ROWS).then(|| format!("{}–{} of ", open.first + 1, (open.first + suggest::ROWS).min(count))).unwrap_or_default();
    let what = match (open.kind, count) {
        (Kind::File, n) if folders => format!("{n} files and folders"),
        (Kind::File, 1) => "1 file".to_string(),
        (Kind::File, n) => format!("{n} files"),
        (Kind::Command, 1) => "1 command".to_string(),
        (Kind::Command, n) => format!("{n} commands"),
    };
    let foot = div()
        .px(px(theme::SPACE_8))
        .pt(px(theme::SPACE_6))
        .pb(px(theme::SPACE_2))
        .flex()
        .justify_between()
        .type_xs()
        .text_color(theme::muted())
        .child(format!("{place}{what}"))
        .child("↑↓ move\u{2003}⏎ pick\u{2003}esc close");
    Some(
        gpui::deferred(
            crate::pieces::float_card()
                .id("suggest")
                .occlude()
                .absolute()
                .bottom_full()
                .left_0()
                .mb(px(theme::SPACE_6))
                .w(px(520.))
                .max_w_full()
                .p(px(theme::SPACE_4))
                .flex()
                .flex_col()
                .children(rows)
                .child(foot),
        )
        .with_priority(2)
        .into_any_element(),
    )
}

const DEMO_FILES: [&str; 12] = [
    "AGENTS.md",
    "Makefile",
    "README.md",
    "cmd/atlas/main.go",
    "docs/deploy.md",
    "docs/quota.md",
    "internal/api/handler.go",
    "internal/api/handler_test.go",
    "internal/quota/limits.go",
    "internal/quota/limits_test.go",
    "internal/store/postgres.go",
    "web/src/App.tsx",
];

const DEMO_COMMANDS: [(&str, &str); 11] = [
    ("compact", "Summarize the conversation to free context."),
    ("goal", "Set, pause, resume or clear the goal."),
    ("investigate", "Root-cause a failure before fixing it."),
    ("plan", "Switch plan mode on or off."),
    ("release", "Cut a versioned release."),
    ("review-board", "A multi-hat review before landing."),
    ("spec", "Design a plan for a non-obvious change."),
    ("status", "Show the session’s settings and usage."),
    ("sweep", "Drain the task queue to a ship-ready bar."),
    ("verify-api", "Confirm an API exists before using it."),
    ("work", "Execute an approved plan with focused checks."),
];
