//! The main window owns these settings. Sparkle owns its two native preferences.
use super::*;
use gpui::AnyElement;
use crate::updater::{Updater, app_version};
use serde::{Deserialize, Serialize};
use std::time::Instant;

#[derive(Clone, Copy, Debug, Default, Deserialize, Serialize, PartialEq, Eq)]
#[serde(rename_all = "lowercase")]
pub enum Runtime {
    #[default]
    Default,
    Docker,
    Container,
}

impl Runtime {
    pub fn command(self) -> Option<&'static str> {
        match self {
            Self::Default => None,
            Self::Docker => Some("docker"),
            Self::Container => Some("container"),
        }
    }

    fn selection_error(self, choice: &live::RuntimeSelection) -> Option<RuntimeIssue> {
        if let Some(issue) = choice.issue.filter(|i| *i != RuntimeIssue::Stopped) {
            return Some(issue);
        }
        // Never save a fallback if the helper returned a different engine.
        let name = self.command()?;
        (!std::path::Path::new(&choice.path).ends_with(name)).then_some(RuntimeIssue::Reader)
    }
}

const TIMEOUTS: [u16; 4] = [10, 30, 60, 120];

#[derive(Clone, Copy, Debug, Deserialize, Serialize, PartialEq, Eq)]
#[serde(default)]
pub struct Preferences {
    pub runtime: Runtime,
    pub idle_minutes: u16,
    pub install_idle: bool,
    /// Build a box whose files are already approved while the window is in the background.
    pub build_idle: bool,
    /// The keys line at the right of the bottom bar, drawn while the keyboard is in use.
    #[serde(rename = "keys_line")]
    pub show_keys: bool,
    /// The one-time note about Control-Tab and the key list was shown on this Mac.
    pub keys_taught: bool,
    /// The guide to the page's keys, drawn while Control alone is held.
    pub show_guide: bool,
}

impl Default for Preferences {
    fn default() -> Self {
        Self { runtime: Runtime::Default, idle_minutes: 30, install_idle: false, build_idle: true, show_keys: false, keys_taught: false, show_guide: true }
    }
}

impl Preferences {
    fn parse(data: &str) -> Self {
        serde_json::from_str::<Self>(data).ok().filter(|p| TIMEOUTS.contains(&p.idle_minutes)).unwrap_or_default()
    }

    pub fn startup() -> Self {
        static INITIAL: std::sync::OnceLock<Preferences> = std::sync::OnceLock::new();
        *INITIAL.get_or_init(|| {
            let data = std::fs::read_to_string(live::config_dir().join("preferences.json")).unwrap_or_default();
            Self::parse(&data)
        })
    }

    fn can_install(self, status: crate::updater::Status) -> bool {
        self.install_idle && status.checks && status.downloads && status.ready
    }

    pub(super) fn save(self) -> std::io::Result<()> {
        let dir = live::config_dir();
        std::fs::create_dir_all(&dir)?;
        crate::files::replace(&dir.join("preferences.json"), &serde_json::to_string(&self)?)
    }
}

#[derive(Clone, Copy, PartialEq, Eq)]
pub enum Sheet {
    About,
    Settings,
    /// The keyboard shortcuts, read from the keymap (`shortcuts.rs`).
    Shortcuts,
    /// A Markdown file an agent left with a task (`views/document.rs`).
    Document,
}

pub fn runtime_notice(issue: RuntimeIssue, cx: &mut Context<Shell>) -> Div {
    use RuntimeIssue::*;
    match issue {
        MissingContainer | Unsupported => {
            let title = if issue == MissingContainer { "Apple Container was not found" } else { "Apple Container needs an update" };
            notice(
                Tone::Warn,
                title,
                "Install Apple Container 1.7.1 or later in the 1.x series on an Apple silicon Mac with macOS 26 or later.",
            )
            .items_center()
            .child(
                button("get-apple", "Get Apple Container", false)
                    .on_click(cx.listener(|_, _, _, cx| cx.open_url("https://github.com/apple/container/releases"))),
            )
        }
        Stopped => notice(Tone::Warn, "Apple Container is stopped", "This page refreshes when Apple Container starts.").items_center().child(
            button("runtime-start", "Start Apple Container", false).on_click(cx.listener(|this, _, _, cx| {
                this.sheet = None;
                this.setup_start_apple(cx)
            })),
        ),
        MissingDocker => {
            notice(Tone::Warn, "Docker was not found", "Install Docker Desktop or OrbStack, or choose another runtime in Settings.")
                .items_center()
                .child(
                    button("get-docker", "Get Docker Desktop", false)
                        .on_click(cx.listener(|_, _, _, cx| cx.open_url("https://www.docker.com/products/docker-desktop/"))),
                )
        }
        Missing => notice(Tone::Warn, "No container runtime found", "Choose a runtime in Settings to check its installation."),
        Configuration => notice(Tone::Warn, "co:op could not find the container runtime set for this Mac", "")
            .items_center()
            .child(diagnostics_button(cx)),
        Reader => notice(Tone::Warn, "co:op could not check the container runtime", "").items_center().child(diagnostics_button(cx)),
    }
}

/// The next step for a runtime problem Settings cannot name more closely: what co:op found, on Boxes.
fn diagnostics_button(cx: &mut Context<Shell>) -> Stateful<Div> {
    let button = button("runtime-diagnostics", "Show Diagnostics", false).on_click(cx.listener(|this, _, _, cx| this.open_diagnostics(cx)));
    crate::controls::probe(button, || "settings diagnostics")
}

/// What a setting that waits for a restart says, in one wording everywhere.
const ON_RESTART: &str = "A change applies after co:op restarts.";

fn inventory_idle(w: &World) -> bool {
    w.listed
        && !w.projects_interrupted
        && w.boxes_loaded
        && !w.runtime_down
        && !w.runtime_switched
        && w.inventory_at.is_some_and(|t| t.elapsed() < Duration::from_secs(12))
        && w.boxes.is_empty()
        && w.runs.is_empty()
        && w.net.runs.live().next().is_none()
        && w.projects.iter().all(|p| {
            p.loaded
                && p.live_status
                && p.task_warning.is_none()
                && p.status_problems.is_empty()
                && p.background_loop == Some(false)
                && !p.forks.iter().any(|f| f.running)
        })
}

#[derive(Default)]
pub(super) struct Idle {
    since: Option<Instant>,
    last: Option<Instant>,
}

impl Idle {
    // Require a full minute of uninterrupted, observed inactivity. A sleep or
    // blocked event loop can't turn a single quiet sample into an idle minute.
    fn elapsed(&mut self, now: Instant, idle: bool) -> bool {
        if !idle || self.last.is_some_and(|last| now.duration_since(last) > Duration::from_secs(5)) {
            self.since = None;
        }
        self.last = Some(now);
        idle && now.duration_since(*self.since.get_or_insert(now)) >= Duration::from_secs(60)
    }
}

impl Shell {
    pub(crate) fn review_blocks_update(&self, cx: &App) -> bool {
        // Only inline comments on forks survive a restart. A closed checkout
        // can still have unsent comments waiting for the person to come back.
        self.checkout.is_some()
            || !self.checkout_notes.is_empty()
            || self.pull_request.is_some()
            || self.comments.iter().any(|(at, comments)| !matches!(at, Landing::Fork { .. }) && comments.iter().any(Comment::unsent))
            || !self.review_note.read(cx).content.trim().is_empty()
    }

    fn idle_for_update(&self, cx: &App) -> bool {
        self.remember
            && self.mode == Mode::Live
            && !self.focused
            && self.session_guard.as_ref().is_some_and(|s| !s.recovering)
            && self.preferences.runtime == Preferences::startup().runtime
            && self.restore_project.is_none()
            && self.warm_project.is_none()
            && self.sheet.is_none()
            && self.lightbox.is_none()
            && self.setup.is_none()
            && self.approve.is_none()
            && !self.review_blocks_update(cx)
            && self.opening.is_none()
            && !self.sending
            && !self.creating
            && self.editing.is_none()
            && self.composing.is_none()
            && self.replying.is_none()
            && self.note_replying.is_none()
            && self.fork_ask.is_none()
            && !self.auto_review_open
            && self.review_ask.read(cx).content.trim().is_empty()
            && self.note_drafts.is_empty()
            && self.agent_files.is_empty()
            && self.message_files.is_empty()
            && self.fork_tags.is_empty()
            && self.subtask_editing.is_none()
            && self.adding_account.is_none()
            && !self.op_running()
            && !self.presets.saving()
            && self.pulling.is_empty()
            && self.check_runs.values().all(|op| op.state.try_lock().is_ok_and(|s| s.exit.is_some()))
            && self.consoles.iter().all(|c| c.text.try_lock().is_ok_and(|t| t.exit.is_some()))
            && self.queues.lines().all(|(_, line)| line.items.is_empty())
            && self
                .threads
                .values()
                .chain(self.project_threads.values())
                .chain(self.fork_threads.values())
                .all(|t| !t.busy() && matches!(t.state(), crate::acp::State::Off | crate::acp::State::Failed(_)))
            && self.live.world.try_lock().is_ok_and(|w| inventory_idle(&w))
    }

    pub(super) fn sync_updates(&mut self, cx: &mut Context<Self>) {
        let Some(status) = cx.try_global::<Updater>().map(Updater::status) else { return };
        if self.update_status != Some(status) {
            self.update_status = Some(status);
            cx.notify();
        }
        let idle = self.preferences.can_install(status) && self.idle_for_update(cx);
        if self.idle_update.elapsed(Instant::now(), idle) && self.keep_drafts(cx) && self.idle_for_update(cx) {
            cx.global::<Updater>().install();
        }
    }

    fn set_preferences(&mut self, prefs: Preferences, cx: &mut Context<Self>) {
        if self.mode == Mode::Live && prefs.save().is_err() {
            self.sheet = None;
            self.warn("Could not save settings. Check permissions on the co:op configuration folder.", cx);
            return;
        }
        self.preferences = prefs;
        cx.notify();
    }

    fn choose_runtime(&mut self, runtime: Runtime, cx: &mut Context<Self>) {
        // Dropping the previous task prevents a late reply from overriding a newer click.
        self.runtime_check = None;
        self.runtime_warning = None;
        let Some(name) = runtime.command().filter(|_| self.mode == Mode::Live) else {
            return self.set_preferences(Preferences { runtime, ..self.preferences }, cx);
        };
        self.runtime_check = Some(cx.spawn(async move |this, cx| {
            let choice = cx.background_executor().spawn(async move { live::runtime_selection(Some(name)) }).await;
            let _ = this.update(cx, |this, cx| {
                this.runtime_check = None;
                if let Some(issue) = runtime.selection_error(&choice) {
                    this.runtime_warning = Some(issue);
                    cx.notify();
                    return;
                }
                if runtime != Preferences::startup().runtime {
                    this.runtime_warning = choice.issue;
                }
                this.set_preferences(Preferences { runtime, ..this.preferences }, cx);
            });
        }));
        cx.notify();
    }

    /// Diagnostics, from the Help menu or a runtime problem in Settings: on Boxes, over everything else.
    pub fn open_diagnostics(&mut self, cx: &mut Context<Self>) {
        self.sheet = None;
        if self.lightbox.is_some() {
            self.close_lightbox(cx);
        }
        if !self.is_bare() {
            self.go(Page::Boxes, cx);
        }
        self.show_diagnostics(cx);
    }

    /// The Settings sheet for a screenshot: "configuration" or "reader" shows that runtime
    /// problem, "changed" another runtime chosen than the one running.
    pub fn stage_settings(&mut self, how: &str, window: &mut Window, cx: &mut Context<Self>) {
        self.open_sheet(Sheet::Settings, window, cx);
        match how.split_once(':').unwrap_or((how, "")) {
            ("presets", what) => {
                self.settings_to(SettingsPage::Presets, cx);
                self.stage_presets(what, window, cx);
            }
            ("keyboard", _) => self.settings_to(SettingsPage::Keyboard, cx),
            ("dictation", _) => self.settings_to(SettingsPage::Dictation, cx),
            ("find", what) => self.settings_search.update(cx, |i, cx| i.set_text(what, cx)),
            ("configuration", _) => self.runtime_warning = Some(RuntimeIssue::Configuration),
            ("reader", _) => self.runtime_warning = Some(RuntimeIssue::Reader),
            ("changed", _) => self.preferences.runtime = Runtime::Docker,
            _ => {}
        }
    }

    pub fn open_sheet(&mut self, sheet: Sheet, window: &mut Window, cx: &mut Context<Self>) {
        if self.runtime_check.is_none() {
            self.runtime_warning = None;
        }
        self.run_menu = None;
        self.auto_review_open = false;
        if self.sheet.is_none() {
            self.menu_return = window.focused(cx);
        }
        // Simulated data has no updater to read again: the status its stage set stays.
        if self.mode == Mode::Live || cx.has_global::<Updater>() {
            self.update_status = cx.try_global::<Updater>().map(Updater::status);
        }
        self.sheet = Some(sheet);
        if sheet == Sheet::Settings {
            // The search finds presets by name from any page.
            self.settings_search.update(cx, |i, cx| i.set_text("", cx));
            self.read_presets(cx);
        }
        if let Some(focus) = trap_focus(Trap::Card) {
            window.focus(&focus, cx);
        }
        cx.notify();
    }

    pub fn check_updates(&mut self, window: &mut Window, cx: &mut Context<Self>) {
        match cx.try_global::<Updater>() {
            Some(updater) if !updater.status().ready => updater.check(),
            _ => self.open_sheet(Sheet::About, window, cx),
        }
    }

    fn update_now(&mut self, install_clicked: bool, window: &mut Window, cx: &mut Context<Self>) {
        // Only the explicit restart label authorizes an immediate install, even
        // if a download finished between drawing the button and clicking it.
        if !install_clicked {
            self.check_updates(window, cx);
        } else if self.keep_drafts(cx) {
            if let Some(updater) = cx.try_global::<Updater>() {
                updater.install();
            }
        } else {
            self.sheet = None;
            self.warn("Could not save drafts. Update postponed.", cx);
        }
    }

    pub(super) fn update_link(&self, cx: &mut Context<Self>) -> Option<Stateful<Div>> {
        let s = self.update_status.filter(|s| s.offered || s.ready)?;
        // A row like the pages above it, with its state in their figure column.
        Some(crate::controls::probe(
            action("update-available")
                .mx(px(theme::SPACE_8))
                .mt(px(theme::SPACE_2))
                .px(px(theme::SPACE_12))
                .h(px(theme::HEIGHT_LARGE))
                .rounded(px(theme::RADIUS_8))
                .flex()
                .flex_none()
                .items_center()
                .gap(px(theme::SPACE_8))
                .text_color(theme::muted())
                .font_weight(FontWeight::MEDIUM)
                .hover(|d| d.bg(theme::wash_hover()).text_color(theme::body()))
                .child(super::rail_glyph(icon(Glyph::GoTo, theme::ICON_LG, theme::cyan())))
                .child(div().flex_1().min_w_0().clipped(if s.ready { "Install update" } else { "Update available" }))
                .child(
                    div()
                        .flex_none()
                        .type_xs()
                        .font_weight(FontWeight::SEMIBOLD)
                        .text_color(theme::cyan())
                        .child(if s.ready { "Ready" } else { "New" }),
                )
                .child(super::rail_slot())
                .on_click(cx.listener(move |this, _, window, cx| this.update_now(s.ready, window, cx))),
            || "rail update",
        ))
    }

    pub(super) fn settings_sheet(&self, sheet: Sheet, w: &World, cx: &mut Context<Self>) -> Stateful<Div> {
        let card = match sheet {
            Sheet::Shortcuts => return sheet_frame(self.shortcuts_card(cx), &self.scroll("shortcuts-scroll"), cx),
            Sheet::Document => self.document_card(cx),
            Sheet::About => self.about_card(cx),
            Sheet::Settings => self.settings_card(w, cx),
        };
        sheet_backdrop(card, cx)
    }

    pub(crate) fn close_sheet_button(cx: &mut Context<Self>) -> Stateful<Div> {
        icon_button("settings-close", Glyph::Close, "Closes this panel").on_click(cx.listener(|this, _, _, cx| {
            this.sheet = None;
            cx.notify();
        }))
    }

    fn about_card(&self, cx: &mut Context<Self>) -> Stateful<Div> {
        let row = || div().flex().items_center().justify_between().gap(px(theme::SPACE_12));
        let heading = |s: String| div().type_lg().font_weight(FontWeight::SEMIBOLD).text_color(theme::text()).child(s);
        let (title, says, act) = self.update_line(cx);
        let updates = row()
            .border_t_1()
            .border_color(theme::rule())
            .pt(px(theme::SPACE_16))
            .child(div().min_w_0().child(heading(title)).child(says.type_base().text_color(theme::muted())))
            .children(self.update_status.is_some().then_some(act));
        let card = super::sheet(400.)
            .flex()
            .flex_col()
            .gap(px(theme::SPACE_16))
            .child(row().child(img("coop-lockup.svg").w(px(104.)).h(px(theme::HEIGHT_REGULAR))).child(Self::close_sheet_button(cx)))
            .child(
                row().child(heading(app_version().to_string())).child(
                    button("release-notes", "Release notes", false).on_click(cx.listener(|_, _, _, cx| cx.open_url("https://github.com/AndrewDryga/coop/releases"))),
                ),
            )
            .child(updates);
        div().id("settings-card").occlude().child(card)
    }

    /// Where the app's own update stands: its title, a line under it and the next step.
    fn update_line(&self, cx: &mut Context<Self>) -> (String, Stateful<Div>, Stateful<Div>) {
        let Some(s) = self.update_status else {
            return (
                "Software updates".into(),
                div().id("update-checked").child("This build has no updater. Get the latest Mac app from Releases."),
                button("open-releases", "Open Releases", false).on_click(cx.listener(|_, _, _, cx| cx.open_url("https://github.com/AndrewDryga/coop/releases"))),
            );
        };
        let (title, act) = match (s.ready, s.offered) {
            (true, _) => ("Update downloaded", "Install and restart"),
            (_, true) => ("Update available", "Show the update"),
            _ => ("Software updates", "Check now"),
        };
        let says = match s.last_check {
            Some(at) => ago_after("update-checked", "Last checked", at),
            None => div().id("update-checked").child(crate::updater::NO_CHECKS),
        };
        let act = button("check-now", act, s.ready || s.offered).on_click(cx.listener(move |this, _, window, cx| this.update_now(s.ready, window, cx)));
        (title.into(), says, act)
    }

    /// Every setting, in the order the pages show them.
    fn settings_rows(&self, w: &World, cx: &mut Context<Self>) -> Vec<Setting> {
        use SettingsPage::*;
        let prefs = self.preferences;
        let mut rows = Vec::new();
        let (title, says, act) = self.update_line(cx);
        rows.push(Setting { says: Some(says.into_any_element()), ..Setting::new(General, "Updates", title, "", act).words("version release software update check") });
        if let Some(s) = self.update_status {
            const CHECKS: &str = "Turn on Check for updates first";
            const DOWNLOADS: &str = "Turn on Download updates first";
            rows.push(Setting::new(
                General,
                "Updates",
                "Check for updates",
                "At launch and every four hours.",
                switch("auto-check", s.checks, None).on_click(cx.listener(move |this, _, _, cx| {
                    cx.global::<Updater>().set_checks(!s.checks);
                    this.sync_updates(cx);
                })),
            ));
            rows.push(Setting::new(
                General,
                "Updates",
                "Download updates",
                "Installs them when you quit co:op.",
                switch("auto-download", s.downloads, (!s.checks).then(|| CHECKS.into())).when(s.checks, |d| {
                    d.on_click(cx.listener(move |this, _, _, cx| {
                        cx.global::<Updater>().set_downloads(!s.downloads);
                        this.sync_updates(cx);
                    }))
                }),
            ));
            let why = if !s.checks { Some(CHECKS) } else if !s.downloads { Some(DOWNLOADS) } else { None };
            rows.push(Setting::new(
                General,
                "Updates",
                "Install when idle",
                "Restarts co:op after a minute in the background with no agents, services or queued work in any project.",
                switch("install-idle", prefs.install_idle, why.map(Into::into)).when(why.is_none(), |d| {
                    d.on_click(cx.listener(move |this, _, _, cx| this.set_preferences(Preferences { install_idle: !prefs.install_idle, ..prefs }, cx)))
                }),
            ));
        }
        let minutes = segmented(TIMEOUTS.into_iter().enumerate().map(|(i, value)| {
            let segment = segment(("idle-minutes", i), format!("{value} min"), prefs.idle_minutes == value)
                .on_click(cx.listener(move |this, _, _, cx| this.set_preferences(Preferences { idle_minutes: value, ..prefs }, cx)));
            crate::controls::probe(segment, || format!("settings idle {value}"))
        }));
        rows.push(Setting::new(General, "Super Agent", "Stop an idle box after", "A working agent is never stopped.", minutes).words("super agent timeout minutes"));
        let choices = [(Runtime::Default, "Default"), (Runtime::Docker, "Docker"), (Runtime::Container, "Apple Container")];
        let runtime = segmented(choices.into_iter().enumerate().map(|(i, (value, name))| {
            segment(("runtime", i), name, prefs.runtime == value).on_click(cx.listener(move |this, _, _, cx| this.choose_runtime(value, cx)))
        }));
        rows.push(Setting { below: self.runtime_state(w, cx), ..Setting::new(General, "Boxes", "Container runtime", ON_RESTART, runtime).words("docker orbstack apple container engine") });
        rows.push(Setting::new(
            General,
            "Boxes",
            "Build boxes in the background",
            "Only boxes whose files you approved.",
            switch("build-idle", prefs.build_idle, None).on_click(cx.listener(move |this, _, _, cx| this.set_preferences(Preferences { build_idle: !prefs.build_idle, ..prefs }, cx))),
        ));
        rows.push(Setting::new(
            Keyboard,
            "Keyboard",
            "Show keys in the bottom bar",
            "While you use the keyboard.",
            switch("show-keys", prefs.show_keys, None).on_click(cx.listener(move |this, _, _, cx| this.set_preferences(Preferences { show_keys: !prefs.show_keys, ..prefs }, cx))),
        ));
        rows.push(Setting::new(
            Keyboard,
            "Keyboard",
            "Show every panel’s keys",
            "While you hold Control.",
            switch("show-guide", prefs.show_guide, None).on_click(cx.listener(move |this, _, _, cx| this.set_preferences(Preferences { show_guide: !prefs.show_guide, ..prefs }, cx))),
        ));
        rows.push(
            Setting::new(
                Keyboard,
                "Keyboard",
                "Keyboard shortcuts",
                "Every key co:op answers to.",
                button("settings-shortcuts", "Show the list", false).on_click(cx.listener(|this, _, window, cx| this.open_sheet(Sheet::Shortcuts, window, cx))),
            )
            .words("hotkeys keys"),
        );
        // The microphone dictation listens to: the Mac's default, or one chosen here.
        let mic = if crate::voice::mics().is_empty() {
            Setting::new(Dictation, "Dictation", "Microphone", "This Mac has none connected.", div())
        } else {
            Setting::new(Dictation, "Dictation", "Microphone", "The default follows System Settings.", crate::voice::mic_select(self, cx))
        };
        rows.push(mic.words("voice input speech dictate"));
        rows
    }

    /// What the container runtime needs, under its row.
    fn runtime_state(&self, w: &World, cx: &mut Context<Self>) -> Option<AnyElement> {
        let hint = |s: String| div().flex_1().min_w_0().type_base().text_color(theme::muted()).child(s);
        let prefs = self.preferences;
        if self.runtime_check.is_some() {
            return Some(hint("Checking the selected runtime…".into()).into_any_element());
        }
        let changed = prefs.runtime != Preferences::startup().runtime;
        let issue = self.runtime_warning.or(w.runtime_issue.filter(|_| !changed));
        let notice = issue.filter(|i| !changed || *i != RuntimeIssue::Stopped).map(|issue| runtime_notice(issue, cx));
        let row = || div().flex().items_center().justify_between().gap(px(theme::SPACE_12));
        // macOS reopens through 'open', which inherits this process's
        // COOP_RUNTIME. Default needs a fresh launch from Finder.
        let restart = (changed && self.mode == Mode::Live).then(|| {
            if prefs.runtime != Runtime::Default && live::bundle_dir().is_some() {
                let detail = if issue == Some(RuntimeIssue::Stopped) {
                    "Restarting stops services this app started. Then start Apple Container in Boxes."
                } else {
                    "Restarting stops services this app started."
                };
                row().child(hint(detail.into())).child(button("apply-runtime", "Restart to apply", false).on_click(cx.listener(|this, _, _, cx| {
                    if this.keep_drafts(cx) {
                        cx.restart();
                    } else {
                        this.sheet = None;
                        this.warn("Could not save drafts. Restart postponed.", cx);
                    }
                })))
            } else {
                // A restart from here would keep this launch's runtime: Default takes a new launch.
                row().child(hint("Open co:op again after it quits.".into())).child(button("quit-for-runtime", "Quit co:op", false).on_click(cx.listener(|this, _, _, cx| {
                    if this.keep_drafts(cx) {
                        cx.quit();
                    } else {
                        this.sheet = None;
                        this.warn("Could not save drafts. Quit postponed.", cx);
                    }
                })))
            }
        });
        (notice.is_some() || restart.is_some()).then(|| div().flex().flex_col().gap(px(theme::SPACE_8)).children(notice).children(restart).into_any_element())
    }

    pub(crate) fn settings_to(&mut self, page: SettingsPage, cx: &mut Context<Self>) {
        self.settings_page = page;
        self.run_menu = None;
        self.settings_search.update(cx, |i, cx| i.set_text("", cx));
        if page == SettingsPage::Presets {
            self.read_presets(cx);
        }
        cx.notify();
    }

    fn settings_card(&self, w: &World, cx: &mut Context<Self>) -> Stateful<Div> {
        let query = self.settings_search.read(cx).text().trim().to_lowercase();
        let page = self.settings_page;
        let pages = SettingsPage::ALL.into_iter().enumerate().map(|(i, p)| {
            let on = query.is_empty() && p == page;
            let id = gpui::ElementId::from(("settings-page", i));
            let row = crate::controls::strip_join(action(id.clone()), crate::controls::Strip::Options, &id, on)
                .h(px(theme::HEIGHT_LARGE))
                .px(px(theme::SPACE_12))
                .rounded(px(theme::RADIUS_8))
                .flex()
                .items_center()
                .gap(px(theme::SPACE_8))
                .type_md()
                .text_color(if on { theme::text() } else { theme::muted() })
                .when(on, |d| d.bg(theme::wash_selected()))
                .when(!on, |d| d.hover(|d| d.bg(theme::wash_hover()).text_color(theme::body())))
                .child(icon(p.glyph(), theme::ICON_MD, if on { theme::text() } else { theme::muted() }))
                .child(p.title())
                .on_click(cx.listener(move |this, _, _, cx| this.settings_to(p, cx)));
            crate::controls::probe(row, || format!("settings page {}", p.title()))
        });
        // One Tab stop: the arrows move between the pages.
        let pages: Vec<_> = crate::controls::strip(crate::controls::Strip::Options, || pages.collect());
        let rail = div()
            .w(px(210.))
            .flex_none()
            .p(px(theme::SPACE_12))
            .border_r_1()
            .border_color(theme::rule())
            .flex()
            .flex_col()
            .gap(px(theme::SPACE_2))
            .child(crate::controls::search_field("settings-search-clear", &self.settings_search, cx).mb(px(theme::SPACE_8)))
            .children(pages);
        let words: Vec<&str> = query.split_whitespace().collect();
        let rows: Vec<Setting> = self.settings_rows(w, cx).into_iter().filter(|r| if words.is_empty() { r.page == page } else { r.fits(&words) }).collect();
        let found: Vec<(String, String, String)> = match words.is_empty() {
            true => Vec::new(),
            false => self.presets.found(&query).map(|p| (p.folder.clone(), p.name.clone(), format!("{} · {}", crate::views::presets::owner(w, &p.folder), p.team()))).collect(),
        };
        let none = rows.is_empty() && found.is_empty();
        let title = if words.is_empty() { page.title() } else { "Found" };
        let head = div()
            .flex_none()
            .px(px(theme::SPACE_24))
            .pt(px(theme::SPACE_16))
            .pb(px(theme::SPACE_12))
            .flex()
            .items_center()
            .justify_between()
            .child(title_xl().child(title))
            .child(Self::close_sheet_button(cx));
        let mut body = div().px(px(theme::SPACE_24)).pb(px(theme::SPACE_24)).flex().flex_col().gap(px(theme::SPACE_24));
        if words.is_empty() && page == SettingsPage::Presets {
            body = body.child(crate::views::presets::page(self, w, cx));
        } else {
            // A page of one group needs no heading over it.
            let one = words.is_empty() && rows.iter().all(|r| r.group == rows[0].group);
            let mut groups: Vec<(&'static str, Vec<Setting>)> = Vec::new();
            for row in rows {
                match groups.last_mut().filter(|(g, _)| *g == row.group) {
                    Some((_, list)) => list.push(row),
                    None => groups.push((row.group, vec![row])),
                }
            }
            body = body.children(groups.into_iter().map(|(name, list)| group(name, !one, list.into_iter().map(Setting::draw).collect())));
            if !found.is_empty() {
                let rows = found.into_iter().enumerate().map(|(i, (folder, name, says))| {
                    let key = (folder, name.clone());
                    let open = button(("settings-preset", i), "Open", false).on_click(cx.listener(move |this, _, _, cx| {
                        this.settings_to(SettingsPage::Presets, cx);
                        this.pick_preset(key.clone(), cx);
                    }));
                    Setting::new(SettingsPage::Presets, "Presets", name, says, open).draw()
                });
                body = body.child(group("Presets", true, rows.collect()));
            }
            if none {
                body = body.child(div().type_base().text_color(theme::muted()).child("No setting matches"));
            }
        }
        let body = div().id("settings-scroll").flex_1().min_h_0().overflow_y_scroll().child(body).scrolled(&self.scroll("settings-scroll"));
        let main = div().flex_1().min_w_0().flex().flex_col().child(head).child(body);
        let card = super::sheet(1080.).p_0().h_full().flex().overflow_hidden().child(rail).child(main);
        div().id("settings-card").occlude().max_w(relative(0.94)).h(relative(0.86)).child(card)
    }
}

/// The pages of Settings.
#[derive(Clone, Copy, Debug, Default, PartialEq, Eq)]
pub enum SettingsPage {
    #[default]
    General,
    Presets,
    Keyboard,
    Dictation,
}

impl SettingsPage {
    const ALL: [Self; 4] = [Self::General, Self::Presets, Self::Keyboard, Self::Dictation];

    fn title(self) -> &'static str {
        match self {
            Self::General => "General",
            Self::Presets => "Presets",
            Self::Keyboard => "Keyboard",
            Self::Dictation => "Dictation",
        }
    }

    fn glyph(self) -> Glyph {
        match self {
            Self::General => Glyph::Settings,
            Self::Presets => Glyph::Preset,
            Self::Keyboard => Glyph::Keyboard,
            Self::Dictation => Glyph::Mic,
        }
    }
}

/// One setting: what it is on the left, its control on the right.
struct Setting {
    page: SettingsPage,
    group: &'static str,
    title: String,
    detail: String,
    /// Other words a search finds it by.
    words: &'static str,
    /// The line under the title, when it is more than `detail`.
    says: Option<AnyElement>,
    control: AnyElement,
    below: Option<AnyElement>,
}

impl Setting {
    fn new(page: SettingsPage, group: &'static str, title: impl Into<String>, detail: impl Into<String>, control: impl IntoElement) -> Self {
        Setting { page, group, title: title.into(), detail: detail.into(), words: "", says: None, control: control.into_any_element(), below: None }
    }

    fn words(self, words: &'static str) -> Self {
        Setting { words, ..self }
    }

    fn fits(&self, query: &[&str]) -> bool {
        let text = format!("{} {} {} {} {}", self.page.title(), self.group, self.title, self.detail, self.words).to_lowercase();
        query.iter().all(|q| text.contains(q))
    }

    fn draw(self) -> Div {
        let says = self.says.unwrap_or_else(|| div().child(self.detail).into_any_element());
        let line = div()
            .flex()
            .items_center()
            .gap(px(theme::SPACE_16))
            .child(
                div()
                    .flex_1()
                    .min_w_0()
                    .child(div().type_md().font_weight(FontWeight::MEDIUM).text_color(theme::text()).child(self.title))
                    .child(div().type_base().text_color(theme::muted()).child(says)),
            )
            .child(div().flex_none().child(self.control));
        div().px(px(theme::SPACE_16)).py(px(theme::SPACE_12)).flex().flex_col().gap(px(theme::SPACE_12)).child(line).children(self.below)
    }
}

fn group(name: &'static str, titled: bool, rows: Vec<Div>) -> Div {
    let rows = rows.into_iter().enumerate().map(|(i, row)| row.when(i > 0, |d| d.border_t_1().border_color(theme::rule())));
    div()
        .flex()
        .flex_col()
        .gap(px(theme::SPACE_8))
        .when(titled, |d| d.child(div().type_sm().font_weight(FontWeight::SEMIBOLD).text_color(theme::muted()).child(name)))
        .child(div().rounded(px(theme::RADIUS_12)).border_1().border_color(theme::ring()).bg(theme::surface()).children(rows))
}

/// The dimmed backdrop a sheet's card sits on. A click beside the card closes the sheet.
fn sheet_frame(card: Div, scroll: &Scroll, cx: &mut Context<Shell>) -> Stateful<Div> {
    sheet_backdrop(div().id("settings-scroll").occlude().max_h(relative(0.92)).overflow_y_scroll().child(card).scrolled(scroll), cx)
}

fn sheet_backdrop(card: Stateful<Div>, cx: &mut Context<Shell>) -> Stateful<Div> {
    let (dim, card) = dialog_entry("sheet", 0.78, card);
    div()
        .id("settings-sheet")
        .absolute()
        .inset_0()
        .occlude()
        .flex()
        .items_center()
        .justify_center()
        .bg(dim)
        .when_some(trap_focus(Trap::Card), |d, focus| d.track_focus(&focus))
        // keys: Escape closes the sheet
        .child(div().absolute().inset_0().id("settings-backdrop").on_click(cx.listener(|this, _, _, cx| this.dismiss(cx))))
        .child(card)
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn apple_selection_requires_the_right_cli_but_can_start_a_stopped_service() {
        use RuntimeIssue::*;
        let check = |json| Runtime::Container.selection_error(&serde_json::from_str(json).unwrap());
        assert_eq!(check(r#"{"path":"/usr/local/bin/container"}"#), None);
        assert_eq!(check(r#"{"path":"/usr/local/bin/container","issue":"stopped"}"#), None);
        assert_eq!(check(r#"{"path":"/usr/local/bin/container","issue":"unsupported"}"#), Some(Unsupported));
        assert_eq!(check(r#"{"path":"","issue":"missing_container"}"#), Some(MissingContainer));
        assert_eq!(check(r#"{"path":"","issue":"configuration"}"#), Some(Configuration));
        assert_eq!(check(r#"{"path":"/usr/local/bin/docker"}"#), Some(Reader));
        assert_eq!(check(r#"{"path":""}"#), Some(Reader));
    }

    #[test]
    fn safe_defaults_and_valid_preferences_round_trip() {
        let prefs = Preferences::default();
        assert_eq!((prefs.idle_minutes, prefs.runtime.command(), prefs.install_idle), (30, None, false));
        for bad in ["", "{}", r#"{"runtime":"unknown"}"#, r#"{"idle_minutes":0,"install_idle":true}"#] {
            assert_eq!(Preferences::parse(bad), prefs);
        }
        let chosen = Preferences { runtime: Runtime::Container, idle_minutes: 120, install_idle: true, build_idle: false, show_keys: false, keys_taught: true, show_guide: false };
        assert_eq!(Preferences::parse(&serde_json::to_string(&chosen).unwrap()), chosen);
        assert_eq!(chosen.runtime.command(), Some("container"));
        assert_eq!(Runtime::Docker.command(), Some("docker"));
    }

    #[test]
    fn restart_needs_recent_complete_inventory_across_projects() {
        let mut w = World { listed: true, boxes_loaded: true, ..World::default() };
        assert!(!inventory_idle(&w));
        w.inventory_at = Some(Instant::now() - Duration::from_secs(30));
        assert!(!inventory_idle(&w));
        w.inventory_at = Some(Instant::now());
        assert!(inventory_idle(&w));
        w.runtime_switched = true;
        assert!(!inventory_idle(&w));
        w.runtime_switched = false;
        w.runtime_down = true;
        assert!(!inventory_idle(&w));
        w.runtime_down = false;
        w.projects.push(Project::default());
        assert!(!inventory_idle(&w));
        w.projects[0].loaded = true;
        w.projects[0].background_loop = Some(false);
        assert!(!inventory_idle(&w));
        w.projects[0].live_status = true;
        assert!(inventory_idle(&w));
        w.projects[0].background_loop = Some(true);
        assert!(!inventory_idle(&w));
        w.projects[0].background_loop = Some(false);
        w.boxes.push(BoxStat::default());
        assert!(!inventory_idle(&w));
    }

    #[test]
    fn automatic_restart_requires_both_opt_ins_and_a_downloaded_update() {
        use crate::updater::Status;
        let ready = Status { checks: true, downloads: true, ready: true, offered: false, last_check: None };
        let prefs = Preferences { install_idle: true, ..Preferences::default() };
        assert!(prefs.can_install(ready));
        assert!(!Preferences::default().can_install(ready));
        assert!(!prefs.can_install(Status { ready: false, offered: true, ..ready }));
        assert!(!prefs.can_install(Status { checks: false, ..ready }));
        assert!(!prefs.can_install(Status { downloads: false, ..ready }));
    }

    #[test]
    fn idle_streak_is_reset_by_work_and_sleep() {
        let mut guard = Idle::default();
        let start = Instant::now();
        let at = |s| start + Duration::from_secs(s);
        for i in 0..60 {
            assert!(!guard.elapsed(at(i), true));
        }
        assert!(!guard.elapsed(at(60), false));
        assert!(!guard.elapsed(at(61), true));
        assert!(!guard.elapsed(at(500), true));
        for i in 501..560 {
            assert!(!guard.elapsed(at(i), true));
        }
        assert!(guard.elapsed(at(560), true));
    }
}
