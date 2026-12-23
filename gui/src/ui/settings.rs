//! The main window owns these settings. Sparkle owns its two native preferences.
use super::*;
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
const ON_RESTART: &str = "Applies after co:op restarts.";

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
        match how {
            "configuration" => self.runtime_warning = Some(RuntimeIssue::Configuration),
            "reader" => self.runtime_warning = Some(RuntimeIssue::Reader),
            "changed" => self.preferences.runtime = Runtime::Docker,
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
        if sheet == Sheet::Shortcuts {
            return sheet_frame(self.shortcuts_card(cx), cx);
        }
        let prefs = self.preferences;
        let about = sheet == Sheet::About;
        let heading = |s: &str| div().type_lg().font_weight(FontWeight::SEMIBOLD).text_color(theme::text()).child(s.to_string());
        let hint = |s: &str| div().type_base().text_color(theme::muted()).child(s.to_string());
        let row = || div().flex().items_center().justify_between().gap(px(theme::SPACE_12));
        let group = || div().flex().flex_col().gap(px(theme::SPACE_8)).border_t_1().border_color(theme::rule()).pt(px(theme::SPACE_16));
        // The title and the close button stay put: only what is under them scrolls.
        let head = row()
            .flex_none()
            .child(if about {
                img("coop-lockup.svg").w(px(104.)).h(px(theme::HEIGHT_REGULAR)).into_any_element()
            } else {
                title_xl().child("Settings").into_any_element()
            })
            .child(icon_button("settings-close", Glyph::Close, "Closes this panel").on_click(cx.listener(|this, _, _, cx| this.dismiss(cx))));
        let mut card = div().flex().flex_col().gap(px(theme::SPACE_16));
        if about {
            card = card.child(
                row().child(heading(app_version())).child(
                    button("release-notes", "Release notes", false)
                        .on_click(cx.listener(|_, _, _, cx| cx.open_url("https://github.com/AndrewDryga/coop/releases"))),
                ),
            );
        }
        let mut updates = group();
        if let Some(s) = self.update_status {
            let label = if s.ready {
                "Install and restart"
            } else if s.offered {
                "Show the update"
            } else {
                "Check for updates"
            };
            updates = updates.child(
                row()
                    .child(
                        div()
                            .child(heading(if s.ready {
                                "Update downloaded"
                            } else if s.offered {
                                "Update available"
                            } else {
                                "Software updates"
                            }))
                            .child(match s.last_check {
                                Some(at) => {
                                    ago_after("update-checked", "Last checked", at).type_base().text_color(theme::muted())
                                }
                                None => hint(crate::updater::NO_CHECKS).id("update-checked"),
                            }),
                    )
                    .child(
                        button("check-now", label, s.ready || s.offered)
                            .on_click(cx.listener(move |this, _, window, cx| this.update_now(s.ready, window, cx))),
                    ),
            );
            if !about {
                let allowed = s.checks && s.downloads;
                updates = updates
                    .child(checkbox("auto-check", "Check at launch and every four hours", s.checks).on_click(cx.listener(
                        move |this, _, _, cx| {
                            cx.global::<Updater>().set_checks(!s.checks);
                            this.sync_updates(cx);
                        },
                    )))
                    // Each option needs the ones above it: set in under them, and saying so while it is off.
                    .child(
                        checkbox_if(
                            "auto-download",
                            "Download updates and install on quit",
                            s.downloads,
                            s.checks,
                            "Turn on Check at launch and every four hours first.",
                        )
                        .ml(px(theme::SPACE_24))
                        .when(s.checks, |d| {
                            d.on_click(cx.listener(move |this, _, _, cx| {
                                cx.global::<Updater>().set_downloads(!s.downloads);
                                this.sync_updates(cx);
                            }))
                        }),
                    )
                    .child(
                        checkbox_if(
                            "install-idle",
                            "Install and restart when idle",
                            prefs.install_idle,
                            allowed,
                            if s.checks { "Turn on Download updates and install on quit first." } else { "Turn on Check at launch and every four hours first." },
                        )
                        .ml(px(theme::SPACE_24))
                        .when(allowed, |d| {
                            d.on_click(cx.listener(move |this, _, _, cx| {
                                this.set_preferences(Preferences { install_idle: !prefs.install_idle, ..prefs }, cx);
                            }))
                        }),
                    )
                    .child(hint(
                        "These apply at once. Installing when idle waits for a minute in the background with no agents, services or queued work in any project.",
                    ));
            }
        } else {
            updates = updates
                .child(heading("Software updates"))
                .child(hint("This build has no updater. Get the latest Mac app from Releases."))
                .when(!about, |d| {
                    d.child(
                        row().child(
                            button("open-releases", "Open Releases", false)
                                .on_click(cx.listener(|_, _, _, cx| cx.open_url("https://github.com/AndrewDryga/coop/releases"))),
                        ),
                    )
                });
        }
        card = card.child(updates);
        if !about {
            let choices = [(Runtime::Default, "Default"), (Runtime::Docker, "Docker"), (Runtime::Container, "Apple Container")];
            let runtime = segmented(choices.into_iter().enumerate().map(|(i, (value, name))| {
                segment(("runtime", i), name, prefs.runtime == value)
                    .on_click(cx.listener(move |this, _, _, cx| this.choose_runtime(value, cx)))
            }));
            let minutes = segmented(TIMEOUTS.into_iter().enumerate().map(|(i, value)| {
                let segment = segment(("idle-minutes", i), format!("{value} min"), prefs.idle_minutes == value)
                    .on_click(cx.listener(move |this, _, _, cx| this.set_preferences(Preferences { idle_minutes: value, ..prefs }, cx)));
                crate::controls::probe(segment, || format!("settings idle {value}"))
            }));
            let changed = prefs.runtime != Preferences::startup().runtime;
            let mut engines = group().child(heading("Preferred container runtime")).child(row().child(runtime));
            if self.runtime_check.is_some() {
                engines = engines.child(hint("Checking the selected runtime…"));
            } else {
                let issue = self.runtime_warning.or(w.runtime_issue.filter(|_| !changed));
                if let Some(issue) = issue.filter(|i| !changed || *i != RuntimeIssue::Stopped) {
                    engines = engines.child(runtime_notice(issue, cx));
                }
                // macOS reopens through 'open', which inherits this process's
                // COOP_RUNTIME. Default needs a fresh launch from Finder.
                if changed && prefs.runtime != Runtime::Default && self.mode == Mode::Live && live::bundle_dir().is_some() {
                    let detail = if issue == Some(RuntimeIssue::Stopped) {
                        format!("{ON_RESTART} Restarting stops services this app started. Then start Apple Container in Boxes.")
                    } else {
                        format!("{ON_RESTART} Restarting stops services this app started.")
                    };
                    engines = engines.child(row().child(hint(&detail)).child(button("apply-runtime", "Restart to apply", false).on_click(
                        cx.listener(|this, _, _, cx| {
                            if this.keep_drafts(cx) {
                                cx.restart();
                            } else {
                                this.sheet = None;
                                this.warn("Could not save drafts. Restart postponed.", cx);
                            }
                        }),
                    )));
                } else if changed && self.mode == Mode::Live {
                    // A restart from here would keep this launch's runtime: Default takes a new launch.
                    engines = engines.child(row().child(hint(&format!("{ON_RESTART} Open it again after it quits."))).child(
                        button("quit-for-runtime", "Quit co:op", false).on_click(cx.listener(|this, _, _, cx| {
                            if this.keep_drafts(cx) {
                                cx.quit();
                            } else {
                                this.sheet = None;
                                this.warn("Could not save drafts. Quit postponed.", cx);
                            }
                        })),
                    ));
                } else if changed {
                    engines = engines.child(hint(ON_RESTART));
                } else if issue.is_none() {
                    engines = engines.child(hint(&format!("Default uses co:op’s setting for this Mac. {ON_RESTART}")));
                }
            }
            card = card.child(engines).child(
                group()
                    .child(heading("Stop idle Super Agent boxes after"))
                    .child(row().child(minutes))
                    .child(hint("Applies at once. Active work continues. Task and fork agents keep their own timeout.")),
            )
            .child(
                group()
                    .child(heading("Box builds"))
                    .child(checkbox("build-idle", "Build boxes while co:op is in the background", prefs.build_idle).on_click(cx.listener(
                        move |this, _, _, cx| this.set_preferences(Preferences { build_idle: !prefs.build_idle, ..prefs }, cx),
                    )))
                    .child(hint("One at a time, and only a box whose files you already approved. Files that wait for your review are never built this way.")),
            )
            .child(
                group()
                    .child(heading("Keyboard"))
                    .child(checkbox("show-keys", "Show the focused panel’s keys in the bottom bar", prefs.show_keys).on_click(cx.listener(
                        move |this, _, _, cx| this.set_preferences(Preferences { show_keys: !prefs.show_keys, ..prefs }, cx),
                    )))
                    .child(hint("A line at the right of the bottom bar, drawn only while you use the keyboard."))
                    .child(checkbox("show-guide", "Show the guide while Control is held", prefs.show_guide).on_click(cx.listener(
                        move |this, _, _, cx| this.set_preferences(Preferences { show_guide: !prefs.show_guide, ..prefs }, cx),
                    )))
                    .child(hint("Every panel’s keys over the window, until you let go. Nothing is pressed from it.")),
            );
            // The microphone dictation listens to: the Mac's default, or one chosen here.
            if !crate::voice::mics().is_empty() {
                card = card.child(
                    group()
                        .child(heading("Dictation microphone"))
                        .child(div().flex().child(crate::voice::mic_select(self, cx)))
                        .child(hint("Used the next time you dictate a message. The default follows System Settings, Sound.")),
                );
            }
        }
        let body = div().id("settings-scroll").flex_1().min_h_0().overflow_y_scroll().child(card);
        let card = super::sheet(if about { 400. } else { 500. }).min_h_0().flex().flex_col().gap(px(theme::SPACE_16)).child(head).child(body);
        sheet_backdrop(div().id("settings-card").occlude().max_h(relative(0.92)).flex().flex_col().child(card), cx)
    }
}

/// The dimmed backdrop a sheet's card sits on. A click beside the card closes the sheet.
fn sheet_frame(card: Div, cx: &mut Context<Shell>) -> Stateful<Div> {
    sheet_backdrop(div().id("settings-scroll").occlude().max_h(relative(0.92)).overflow_y_scroll().child(card), cx)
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
