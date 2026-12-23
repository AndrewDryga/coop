//! The welcome page of a first launch, and the page that sets one project up.
use gpui::{AnyElement, Context, Div, FontWeight, IntoElement, SharedString, div, img, prelude::*, px, uniform_list};

use crate::controls::{ButtonSize, action, button, icon_button, idle_button, toggle_chip};
use crate::model::*;
use crate::onboard::{FixStage, Setup, Step, ToolFix};
use crate::setup::{self, Runtime};
use crate::theme::{self, MONO, alpha};
use crate::ui::*;

pub fn render(shell: &Shell, w: &World, cx: &mut Context<Shell>) -> Div {
    match (&shell.setup, &shell.new_project) {
        (Some(s), _) => page(shell, s, w, cx),
        (None, Some(form)) => new_project(shell, form, cx),
        (None, None) => welcome(shell, w, cx),
    }
}

/// The size the two pages use for the button that does what a person came to do, and its
/// waiting form. The only button bigger than Large.
const HERO: ButtonSize = ButtonSize { height: 38., pad: theme::SPACE_20, text: theme::TEXT_LG, line: theme::LINE_LG, radius: theme::RADIUS_10 };

fn welcome(shell: &Shell, w: &World, cx: &mut Context<Shell>) -> Div {
    div()
        .flex_1()
        .min_h_0()
        .flex()
        .flex_col()
        .items_center()
        .justify_center()
        .gap(px(theme::SPACE_16))
        .px(px(40.))
        // A folder dropped anywhere on the page opens it.
        .on_drop(cx.listener(|this, dropped: &gpui::ExternalPaths, _, cx| this.add_projects(dropped.paths().to_vec(), cx)))
        .child(img("coop-lockup.svg").w(px(176.)).h(px(48.)))
        .child(
            // The page's title, at the figure's size: the welcome has no title bar.
            title_page()
                .type_figure()
                // With the column's gap, 28 points under the lockup.
                .mt(px(theme::SPACE_12))
                // Wide enough for the sentence on one line at the default window size.
                .max_w(px(720.))
                .text_align(gpui::TextAlign::Center)
                .child("Run coding agents in parallel, each in its own\u{a0}box."),
        )
        .child(
            div()
                .max_w(px(600.))
                .text_align(gpui::TextAlign::Center)
                .type_read()
                .font_features(theme::features_read())
                .text_color(theme::body())
                .child("Open a project folder, or start a new one. You see every file co:op adds before it is written."),
        )
        .child(
            div()
                .mt(px(theme::SPACE_12))
                .flex()
                .items_center()
                .gap(px(theme::SPACE_8))
                .child(
                    HERO.button("welcome-open", "Open a project", true)
                        .gap(px(theme::SPACE_8))
                        .child(div().type_sm().font_weight(FontWeight::MEDIUM).text_color(alpha(theme::on_accent(), 0.7)).child("⌘O"))
                        .on_click(cx.listener(|this, _, _, cx| this.choose_project(cx))),
                )
                .child(
                    HERO.button("welcome-new", "New project", false)
                        .tipped("Makes a new folder for a project, in a place you choose, and sets it up.")
                        .on_click(cx.listener(|this, _, _, cx| this.new_project_open(cx))),
                )
                .child(
                    HERO.button("welcome-clone", "Clone from a URL", false)
                        .tipped("Clones a repository from an https or ssh address into a new folder, and sets it up.")
                        .on_click(cx.listener(|this, _, _, cx| this.clone_open(cx))),
                )
                .child(
                    HERO.button("welcome-demo", "Try a demo project", false)
                        .tipped("Opens a sample project with simulated agents. Nothing is installed, and no account is used.")
                        .on_click(cx.listener(|this, _, window, cx| this.enter_demo(window, cx))),
                ),
        )
        .child(div().type_base().text_color(theme::muted()).child(match &shell.opening {
            Some(name) => format!("Reading {name}…"),
            None => "You can also drop a folder on this window.".to_string(),
        }))
        .children(
            (!w.notes.is_empty())
                .then(|| div().mt(px(theme::SPACE_12)).w_full().max_w(px(560.)).child(notice(Tone::Fail, "co:op could not start", w.notes.join(" ")))),
        )
}

#[derive(Clone, Copy, PartialEq)]
enum Mark {
    Done,
    Todo,
    Busy,
    /// Waits for one press, as a warning `notice` does.
    Problem,
    /// Something broke, as a failed `notice` does.
    Failed,
}

fn mark(m: Mark) -> AnyElement {
    match m {
        Mark::Done => icon(Glyph::Passed, theme::ICON_LG, theme::success()).into_any_element(),
        Mark::Todo => icon(Glyph::Idle, theme::ICON_LG, theme::glyph_idle()).into_any_element(),
        Mark::Problem => icon(Glyph::Warning, theme::ICON_LG, theme::warning()).into_any_element(),
        Mark::Failed => icon(Glyph::Failed, theme::ICON_LG, theme::danger()).into_any_element(),
        Mark::Busy => crate::charts::working(Glyph::Loading, theme::ICON_LG, theme::working()).into_any_element(),
    }
}

/// The mark a line of several parts shows: its most urgent part's.
fn most_urgent(marks: impl Iterator<Item = Mark>) -> Mark {
    let urgency = |m: &Mark| match m {
        Mark::Done => 0,
        Mark::Todo => 1,
        Mark::Busy => 2,
        Mark::Problem => 3,
        Mark::Failed => 4,
    };
    marks.max_by_key(urgency).unwrap_or(Mark::Todo)
}

/// The five lines of the list. A title never changes: the state is in the mark and the sentence.
const GIT: &str = "Git repository";
const RUNTIME: &str = "Container runtime";
const ACCOUNT: &str = "AI account";
const FILES: &str = "Project files";
const SANDBOX: &str = "Sandbox";

/// One state on a line: where it stands, one sentence, what sits under the sentence (a progress
/// bar), what to press, and what opens below the line (a preview with its own buttons).
struct Part {
    mark: Mark,
    detail: SharedString,
    under: Option<AnyElement>,
    actions: Vec<AnyElement>,
    below: Option<AnyElement>,
}

fn part(mark: Mark, detail: impl Into<SharedString>, actions: Vec<AnyElement>) -> Part {
    Part { mark, detail: detail.into(), under: None, actions, below: None }
}

impl Part {
    fn under(mut self, under: AnyElement) -> Self {
        self.under = Some(under);
        self
    }

    fn below(mut self, below: AnyElement) -> Self {
        self.below = Some(below);
        self
    }
}

/// A list line's side padding, the room its mark takes and the gap after it. A panel under a
/// line starts its text at `TEXT_X`, under the line's sentence.
const LINE_PAD: f32 = theme::SPACE_16;
const MARK_W: f32 = 18.;
const LINE_GAP: f32 = theme::SPACE_16;
const TEXT_X: f32 = LINE_PAD + MARK_W + LINE_GAP;

/// One line of the list: its title with the most urgent part's mark, then each part's sentence
/// and buttons, one under the other. A part after the first is something more on the same line,
/// such as the files that are not committed under Project files.
fn list_line(title: &'static str, parts: Vec<Part>) -> Div {
    let m = most_urgent(parts.iter().map(|p| p.mark));
    let mut out = div().flex().flex_col();
    for (i, p) in parts.into_iter().enumerate() {
        let first = i == 0;
        let detail = p.detail;
        out = out
            .child(
                div()
                    .when(first, |d| d.min_h(px(58.)).py(px(theme::SPACE_12)))
                    .when(!first, |d| d.pb(px(theme::SPACE_12)))
                    .px(px(LINE_PAD))
                    .flex()
                    .items_center()
                    .gap(px(LINE_GAP))
                    // A later part leaves the mark's place empty, so its sentence starts under the title.
                    .child(div().flex_none().w(px(MARK_W)).when(first, |d| d.child(mark(m))))
                    .child(
                        div()
                            .flex_1()
                            .min_w_0()
                            .flex()
                            .flex_col()
                            .gap(px(theme::SPACE_1))
                            .when(first, |d| {
                                d.child(div().type_lg().font_weight(FontWeight::MEDIUM).text_color(theme::text()).child(title))
                            })
                            .when(!detail.is_empty(), |d| {
                                d.child(
                                    div()
                                        .type_base()
                                        .text_color(if matches!(p.mark, Mark::Problem | Mark::Failed) { theme::body() } else { theme::muted() })
                                        .child(detail),
                                )
                            })
                            .children(p.under),
                    )
                    .child(div().flex_none().flex().items_center().gap(px(theme::SPACE_8)).children(p.actions)),
            )
            .children(p.below);
    }
    out
}

/// A bar that fills as a build goes through its steps. Before Docker names the first step it
/// shows a short piece, so the line reads as started.
fn progress_bar(step: Option<(u32, u32)>) -> AnyElement {
    // The fill moves from step to step. A build that starts again draws a frame later, from its start.
    let done = eased("setup-progress", step.map_or(0.03, |(n, of)| (n as f32 / of as f32).clamp(0.03, 1.0)), MOVE);
    div()
        .mt(px(theme::SPACE_8))
        .h(px(4.))
        .w_full()
        .rounded(px(theme::RADIUS_2))
        .bg(theme::white(0.08)) // wash: a progress bar's empty track
        .child(div().h_full().w(gpui::relative(done)).rounded(px(theme::RADIUS_2)).bg(theme::cyan()))
        .child(opening_frames().absolute())
        .into_any_element()
}

/// How long a build has run, after its step: " · 42 s", " · 3 min". Empty before it started.
fn ran(at: Option<std::time::Instant>) -> String {
    match at.map(|at| at.elapsed().as_secs()) {
        None => String::new(),
        Some(s) => format!(" · {}", fmt_dur(s)),
    }
}

/// Stop on a long build's line. Stopping interrupts running work, so the first press arms it
/// and a second within 6 s stops it. `n` keeps the ids of the lines apart.
fn stop_build(n: usize, image: bool, shell: &Shell, cx: &mut Context<Shell>) -> AnyElement {
    let armed = shell.delete_waits(&Shell::setup_stop_key(image));
    if armed { danger_button(("setup-stop-build", n), "Stop the build") } else { button(("setup-stop-build", n), "Stop the build", false) }
        .tipped(if armed {
            "Press again to end the build now. Steps it finished are kept for the next build."
        } else {
            "Ends the build. The first press asks, a second one stops it."
        })
        .on_click(cx.listener(move |this, _, _, cx| this.setup_stop_build(image, cx)))
        .into_any_element()
}

fn divider() -> Div {
    div().h(px(1.)).mx(px(LINE_PAD)).bg(theme::rule())
}

fn git_row(shell: &Shell, s: &Setup, cx: &mut Context<Shell>) -> Part {
    let (Some(plan), check) = (&s.plan, &s.check) else { return part(Mark::Busy, "Reading the folder…", Vec::new()) };
    if check.as_ref().is_some_and(|c| !c.git_installed) {
        return part(
            Mark::Problem,
            "Git is not installed. macOS installs it with Apple’s developer tools. This page continues by itself when it is there.",
            vec![
                button("setup-git-install", "Install Git", false)
                    .on_click(cx.listener(|this, _, _, cx| this.setup_install_git(cx)))
                    .into_any_element(),
            ],
        );
    }
    // A fork's .git/config is its agent's, and a fetch there would run what it names.
    if let Some((name, checkout)) = plan.fork.clone() {
        let says = format!("This folder is fork {name} of {checkout}. Run setup and Git fetches in the checkout.");
        return part(
            Mark::Problem,
            says,
            vec![
                button("setup-open-checkout", "Open the checkout", false)
                    .tipped("Opens the checkout’s setup page. Nothing runs in this folder.")
                    .on_click(cx.listener(move |this, _, _, cx| this.open_folders(vec![checkout.clone()], cx)))
                    .into_any_element(),
            ],
        );
    }
    if plan.offers_fetch() {
        // The last Fetch the full history here: running, or ended for want of a password.
        let fetch = shell.history_fetch.as_ref().filter(|op| op.target == s.dir).and_then(|op| op.state.lock().ok());
        if fetch.as_ref().is_some_and(|f| f.exit.is_none()) {
            return part(Mark::Busy, "Fetching the full history…", Vec::new());
        }
        let sign_in = fetch.is_some_and(|f| f.exit != Some(0) && f.push_failure.as_ref().is_some_and(|p| p.reason == AUTH_FAILED));
        let terminal = sign_in.then(|| {
            crate::controls::probe(
                button("setup-git-fetch-terminal", "Fetch in a terminal", false)
                    .tipped("Runs git fetch --unshallow in a terminal tab, where Git can ask for your password or passphrase.")
                    .on_click(cx.listener(|this, _, _, cx| this.setup_fetch_history_in_terminal(cx))),
                || "setup fetch in a terminal",
            )
            .into_any_element()
        });
        return part(
            Mark::Problem,
            "This checkout is a shallow clone, so its history is incomplete. co:op needs the whole history to check an agent’s work, so no task can run here yet. You can still set up and write tasks.",
            vec![
                crate::controls::probe(
                    button("setup-git-fetch", "Fetch the full history", false)
                        .tipped("Runs git fetch --unshallow in this folder. Nothing else is changed.")
                        .on_click(cx.listener(|this, _, _, cx| this.setup_fetch_history(cx))),
                    || "setup fetch history",
                )
                .into_any_element(),
                button("setup-git-recheck", "Check again", false)
                    .tipped("Reads the folder again, after a fetch here or in a terminal.")
                    .on_click(cx.listener(|this, _, _, cx| this.setup_replan(cx)))
                    .into_any_element(),
            ]
            .into_iter()
            .chain(terminal)
            .collect(),
        );
    }
    if plan.git_repository {
        return part(Mark::Done, "", Vec::new());
    }
    if s.choices.git_init {
        return part(Mark::Todo, "A repository is created in this folder together with the project files.", Vec::new());
    }
    part(
        Mark::Todo,
        "This folder is not a Git repository. co:op keeps each agent’s work on a Git branch, so the project has to be one.",
        vec![
            button("setup-git-init", "Create a repository", false)
                .on_click(cx.listener(|this, _, _, cx| this.setup_create_repository(cx)))
                .into_any_element(),
        ],
    )
}

/// The page that offers each runtime's download, opened in the browser.
fn get_runtime(id: &'static str, label: &'static str, url: &'static str, cx: &mut Context<Shell>) -> AnyElement {
    button(id, label, false).on_click(cx.listener(move |_, _, _, cx| cx.open_url(url))).into_any_element()
}

/// Where Apple Container's releases are, for its Get button on the line and in the footer.
const APPLE_RELEASES: &str = "https://github.com/apple/container/releases";

fn get_apple(cx: &mut Context<Shell>) -> AnyElement {
    get_runtime("setup-get-apple", "Get Apple Container", APPLE_RELEASES, cx)
}

thread_local! {
    /// The first Get button on the runtime line, which Choose a runtime focuses.
    static RUNTIME_FOCUS: std::cell::OnceCell<gpui::FocusHandle> = const { std::cell::OnceCell::new() };
}

fn runtime_focus(cx: &mut Context<Shell>) -> gpui::FocusHandle {
    RUNTIME_FOCUS.with(|f| f.get_or_init(|| cx.focus_handle().tab_index(0).tab_stop(true)).clone())
}

/// The footer while no runtime runs: it does not pick a runtime for the person, it moves the
/// keyboard focus to the line's Get buttons.
fn choose_runtime(cx: &mut Context<Shell>) -> AnyElement {
    let focus = runtime_focus(cx);
    HERO.button("setup-next", "Choose a runtime", true)
        .tipped("Moves to the runtime line above, where each runtime has its download page.")
        .on_click(cx.listener(move |_, _, window, cx| window.focus(&focus, cx)))
        .into_any_element()
}

/// One button per runtime co:op works with, each opening its download page.
fn get_runtimes(cx: &mut Context<Shell>) -> Vec<AnyElement> {
    let focus = runtime_focus(cx);
    vec![
        // Focused by the footer's Choose a runtime, which a pointer press shows too.
        button("setup-get-apple", "Get Apple Container", false)
            .track_focus(&focus)
            .focus(|s| s.shadow(crate::controls::focus_ring()))
            .on_click(cx.listener(|_, _, _, cx| cx.open_url(APPLE_RELEASES)))
            .into_any_element(),
        get_runtime("setup-get-orbstack", "Get OrbStack", "https://orbstack.dev/download", cx),
        get_runtime("setup-get-docker", "Get Docker Desktop", "https://www.docker.com/products/docker-desktop/", cx),
    ]
}

fn start_apple(cx: &mut Context<Shell>) -> AnyElement {
    button("setup-apple-start", "Start Apple Container", false)
        .on_click(cx.listener(|this, _, _, cx| this.setup_start_apple(cx)))
        .into_any_element()
}

/// A failed check of Git and the runtime: the notice's title, and the line above it, which
/// says what happens next rather than the title again.
const RUNTIME_UNCHECKED: (&str, &str) = ("co:op could not check this Mac", "co:op asks again every few seconds.");

fn runtime_row(s: &Setup, w: &World, cx: &mut Context<Shell>) -> Part {
    let Some(check) = &s.check else {
        return match &s.check_error {
            // The page asks again every few seconds, so this line clears itself.
            Some(why) => {
                let again = button("setup-runtime-recheck", "Check again", false)
                    .tipped("Asks co:op about Git and the container runtime again.")
                    .on_click(cx.listener(|this, _, _, cx| this.setup_recheck(cx)));
                let (title, line) = RUNTIME_UNCHECKED;
                failure_below(part(Mark::Failed, line, vec![again.into_any_element()]), title, why.clone())
            }
            None => part(Mark::Busy, "Looking for one…", Vec::new()),
        };
    };
    let app = setup::runtime_app();
    match check.runtime {
        Runtime::Ready => {
            let name = match (check.runtime_name.as_str(), app) {
                ("docker", Some((name, _))) => name,
                ("docker", None) => "Docker",
                ("container", _) => "Apple Container",
                _ => "The runtime",
            };
            part(Mark::Done, format!("{name} is running."), Vec::new())
        }
        Runtime::Stopped if check.runtime_name == "container" => {
            part(Mark::Problem, "Apple Container is stopped. This page continues when it starts.", vec![start_apple(cx)])
        }
        Runtime::Stopped => match app {
            Some((name, _)) => part(
                Mark::Problem,
                format!("{name} is not running. Agents run in containers. This page continues when it starts."),
                vec![
                    button("setup-runtime-start", format!("Start {name}"), false)
                        .on_click(cx.listener(|this, _, _, cx| this.setup_start_runtime(cx)))
                        .into_any_element(),
                ],
            ),
            // No app to open: Docker runs some other way here, or not at all.
            None => part(
                Mark::Problem,
                "Docker is not running. Start Docker, or get an app that runs it. This page continues when Docker starts.",
                get_runtimes(cx),
            ),
        },
        Runtime::Missing if check.runtime_name == "container" => part(
            Mark::Problem,
            "Apple Container needs an update: co:op needs 1.7.1 or later in the 1.x series. Start it once the update is installed.",
            vec![get_apple(cx), start_apple(cx)],
        ),
        Runtime::Missing if w.runtime_issue == Some(RuntimeIssue::MissingContainer) => part(
            Mark::Problem,
            "Apple Container was not found. Install it to continue with your selected runtime.",
            vec![get_apple(cx)],
        ),
        Runtime::Missing => part(
            Mark::Todo,
            "No runtime was found. Install Apple Container on macOS 26 or later, or open OrbStack or Docker Desktop. This page continues by itself.",
            get_runtimes(cx),
        ),
    }
}

/// Every agent has its button on this line at every moment, so a wrong press is one more press to
/// undo: the agent whose sign-in is running shows its panel again, and another one stops that
/// sign-in and starts its own.
fn account_row(s: &Setup, w: &World, cx: &mut Context<Shell>) -> Part {
    let signed_in = s.signed_in(w);
    let running = s.login.as_ref().map(|(agent, _)| agent.clone());
    let waits = s.sign_in_waits();
    let agents: Vec<String> = s.plan.as_ref().map(|p| p.agents_available.clone()).unwrap_or_default();
    let buttons = agents
        .into_iter()
        .enumerate()
        .map(|(i, agent)| {
            let name = setup::agent_name(&agent);
            let (done, on) = (signed_in.contains(&agent), running.as_deref() == Some(agent.as_str()));
            let id = ("setup-connect", i);
            if done {
                let why = format!("{name} is signed in.");
                return ButtonSize::REGULAR
                    .icon(icon(Glyph::Passed, theme::ICON_SM, theme::success()))
                    .idle(id, name, why)
                    .into_any_element();
            }
            if waits {
                return ButtonSize::REGULAR
                    .icon(agent_icon(&agent, RunKind::Run, theme::ICON_SM, theme::text_disabled()))
                    .idle(id, name, "The sign-in runs in a box. The sandbox is still being built.")
                    .into_any_element();
            }
            let why = match &running {
                Some(_) if on => "Shows this sign-in again.".to_string(),
                Some(other) => format!("Stops the sign-in to {} and starts this one.", setup::agent_name(other)),
                None => format!("Signs in to {name} in a panel below."),
            };
            ButtonSize::REGULAR
                .icon(agent_icon(&agent, RunKind::Run, theme::ICON_SM, if on { theme::cyan() } else { theme::text() }))
                .button(id, name, false)
                // The sign-in running now is lit in the color of work.
                .when(on, |d| d.bg(alpha(theme::cyan(), 0.14)).border_color(alpha(theme::cyan(), 0.55)))
                .tipped(why)
                .on_click(cx.listener(move |this, _, _, cx| this.setup_connect(&agent, cx)))
                .into_any_element()
        })
        .collect();
    if let Some(agent) = &running {
        let detail = format!(
            "Signing in to {}. Follow the steps in the panel below.",
            setup::agent_name(agent)
        );
        return part(Mark::Busy, detail, buttons);
    }
    if !signed_in.is_empty() {
        let names: Vec<String> = signed_in.iter().map(|a| setup::agent_name(a)).collect();
        let detail = format!("{} {} signed in.", setup::list(&names), if names.len() == 1 { "is" } else { "are" });
        return part(Mark::Done, detail, buttons);
    }
    if waits {
        return part(Mark::Todo, "Opens once the sandbox is built.", buttons);
    }
    part(Mark::Todo, "Sign in with a subscription you already have. co:op keeps the sign-in on this Mac.", buttons)
}

/// Reading the project failed: the notice's title, and the line above it.
const READ_FAILED: (&str, &str) = ("co:op could not read this project", "co:op reads the project to list the files it would write.");

fn files_row(s: &Setup, cx: &mut Context<Shell>) -> Part {
    if let Some(why) = &s.plan_error {
        let again = button("setup-replan", "Try again", false).on_click(cx.listener(|this, _, _, cx| this.setup_replan(cx)));
        let (title, line) = READ_FAILED;
        return failure_below(part(Mark::Failed, line, vec![again.into_any_element()]), title, why.clone());
    }
    let Some(plan) = &s.plan else { return part(Mark::Busy, "Reading the project…", Vec::new()) };
    if plan.done() {
        return set_up_part(plan, commit_unchecked(s));
    }
    if s.applying {
        return part(Mark::Busy, "Writing the files…", Vec::new());
    }
    if !plan.ready {
        return part(Mark::Todo, "Shown once the folder is a Git repository.", Vec::new());
    }
    let (new, changed) = (plan.files().filter(|c| !c.changes).count(), plan.files().filter(|c| c.changes).count());
    let look = || {
        crate::controls::probe(button("setup-review", if s.reviewing { "Hide the files" } else { "Review the files" }, false), || "setup review")
            .on_click(cx.listener(|this, _, _, cx| this.setup_review(cx)))
            .into_any_element()
    };
    // A project co:op set up before is done here, unless the person accepted a change to it.
    if !s.writes(plan) {
        return set_up_part(plan, commit_unchecked(s));
    }
    let count = |n: usize, word: &str| format!("{n} file{} {word}", if n == 1 { "" } else { "s" });
    let detail = match (new, changed) {
        (n, 0) => format!("{} to add. Your other files stay as they are.", count(n, "")).replace("  ", " "),
        (0, c) => format!("{} to change.", count(c, "")).replace("  ", " "),
        (n, c) => format!("{} to add and {c} to change. Your other files stay as they are.", count(n, "")).replace("  ", " "),
    };
    part(if s.planning { Mark::Busy } else { Mark::Todo }, detail, vec![look()])
}

/// The Project files line once co:op's files are written: set up, or not yet while some of them
/// are not committed, which the part under it lists.
fn set_up_part(plan: &setup::Plan, unchecked: bool) -> Part {
    match set_up_words(plan.uncommitted.len(), unchecked, fork_box_waits(plan).as_deref()) {
        (true, words) => part(Mark::Done, words, Vec::new()),
        (false, words) => part(Mark::Todo, words, Vec::new()),
    }
}

/// Whether the project is set up, and the sentence that says so: not while setup files wait
/// to be committed, nor while the last commit could not be read to know whether it holds them,
/// nor while a file a fork's box copies (`waits`, from `fork_box_waits`) is not committed.
fn set_up_words(uncommitted: usize, unchecked: bool, waits: Option<&str>) -> (bool, String) {
    match uncommitted {
        0 if unchecked => (false, "co:op’s files are written; the last commit could not be checked.".into()),
        0 => match waits {
            Some(file) => (false, format!("co:op’s files are written; {file} is not committed yet.")),
            None => (true, "co:op is set up in this project.".into()),
        },
        1 => (false, "co:op’s files are written; 1 is not committed yet.".into()),
        n => (false, format!("co:op’s files are written; {n} are not committed yet.")),
    }
}

/// The languages the sandbox cannot build yet, with coop's offer to add them: a part of the
/// Project files line. `None` when the sandbox has what the project needs.
fn tools_row(s: &Setup, cx: &mut Context<Shell>) -> Option<Part> {
    if s.choices.pin_tools {
        let detail = "The project’s languages are added to .tool-versions together with the files. The sandbox is built with them.";
        return Some(part(Mark::Todo, detail, Vec::new()));
    }
    let plan = s.plan.as_ref()?;
    let Some((title, detail)) = plan.tools_question.clone() else {
        // co:op will not guess a version the project does not name, so it says what to write.
        let (title, detail) = plan.notices.iter().find(|(title, _)| title.starts_with("Agents cannot build"))?.clone();
        let again = button("setup-tools-replan", "Check again", false)
            .tipped("Reads the project again, after .tool-versions names the version.")
            .on_click(cx.listener(|this, _, _, cx| this.setup_replan(cx)));
        return Some(part(Mark::Problem, format!("{title}. {detail}"), vec![again.into_any_element()]));
    };
    let add = button("setup-pin-tools", "Add to the sandbox", false).on_click(cx.listener(|this, _, _, cx| this.setup_pin_tools(cx)));
    Some(part(Mark::Todo, format!("{title}. {detail}"), vec![add.into_any_element()]))
}

/// co:op's offer to add its instructions to an AGENTS.md the project already had. Preview changes
/// shows the change below the line and chooses nothing; only its Accept adds the change to the
/// files to write. `None` when the file is coop's own or already has the section.
fn instructions_row(shell: &Shell, s: &Setup, cx: &mut Context<Shell>) -> Option<Part> {
    let offer = s.plan.as_ref()?.instructions.as_ref()?;
    let lacks = "Your AGENTS.md lacks co:op’s instructions. Add its task queue and commit rules after your own.";
    let note = |detail: String| match &s.instructions_note {
        Some(why) => (Mark::Problem, format!("{why}\n{detail}")),
        None => (Mark::Todo, detail),
    };
    if s.choices.add_instructions || offer.selected {
        let detail = match offer.update {
            true => "AGENTS.md is updated: only co:op’s marked section changes.",
            false => "AGENTS.md is included: co:op’s instructions follow yours.",
        };
        let undo = button("setup-keep-instructions", "Keep original", false)
            .tipped("Takes the change out of the files to write.")
            .on_click(cx.listener(|this, _, _, cx| this.setup_leave_instructions(cx)));
        return Some(part(Mark::Done, detail, vec![undo.into_any_element()]));
    }
    if !offer.available {
        let detail = format!("{lacks} {}", offer.reason);
        let copy = button("setup-copy-instructions", "Copy the section", false)
            .tipped("Copies co:op’s instructions, to paste into AGENTS.md yourself.")
            .on_click(cx.listener(|this, _, _, cx| this.copy_setup_instructions(cx)));
        return Some(part(Mark::Problem, detail, vec![copy.into_any_element()]));
    }
    // The preview has its own Accept and Cancel.
    let actions = match s.instructions_preview {
        Some(_) => Vec::new(),
        None => vec![
            button("setup-add-instructions", "Preview the change", false)
                .tipped("Shows the change to AGENTS.md. Nothing is added to the files to write until you accept it.")
                .on_click(cx.listener(|this, _, _, cx| this.setup_preview_instructions(cx)))
                .into_any_element(),
        ],
    };
    let detail = match offer.update {
        true => "AGENTS.md has an older version of co:op’s section. Preview the latest one. Your own instructions stay as they are.".to_string(),
        false => lacks.to_string(),
    };
    let (mark, detail) = note(detail);
    let line = part(mark, detail, actions);
    Some(match &s.instructions_preview {
        Some(preview) => line.below(instructions_preview(shell, preview, cx).into_any_element()),
        None => line,
    })
}

/// The offer for AGENTS.md as the first row of the setup review's file list, and how tall it is
/// while the list is the whole panel. A press on the row opens the change under it; only Accept
/// adds it to the files to write. Empty when there is nothing to offer.
fn instructions_item(shell: &Shell, s: &Setup, wide: bool, cx: &mut Context<Shell>) -> (Vec<AnyElement>, f32) {
    let Some(offer) = s.plan.as_ref().and_then(|p| p.instructions.as_ref()) else { return (Vec::new(), 0.) };
    let included = s.choices.add_instructions || offer.selected;
    let open = s.instructions_preview.is_some() && !included && offer.available;
    let (says, state, color): (String, &'static str, gpui::Hsla) = match (included, offer.available, offer.update) {
        (true, _, true) => ("Only co:op’s marked section changes.".into(), "included", theme::success()),
        (true, _, false) => ("co:op’s instructions follow yours.".into(), "included", theme::success()),
        (false, false, _) => (format!("Lacks co:op’s instructions. {}", offer.reason), "not added", theme::warning()),
        (false, true, true) => ("Has an older version of co:op’s section. Your own instructions stay as they are.".into(), "optional", theme::muted()),
        (false, true, false) => ("Add co:op’s task queue and commit rules after your own.".into(), "optional", theme::muted()),
    };
    let says = match &s.instructions_note {
        Some(why) => format!("{why} {says}"),
        None => says,
    };
    let title = div().min_w_0().font_weight(FontWeight::MEDIUM).text_color(theme::text()).clipped("AGENTS.md");
    let press = match (included, offer.available) {
        (true, _) => Some(
            button("setup-keep-instructions", "Keep original", false)
                .tipped("Takes the change out of the files to write.")
                .on_click(cx.listener(|this, _, _, cx| {
                    cx.stop_propagation();
                    this.setup_leave_instructions(cx)
                })),
        ),
        (false, false) => Some(
            button("setup-copy-instructions", "Copy the section", false)
                .tipped("Copies co:op’s instructions, to paste into AGENTS.md yourself.")
                .on_click(cx.listener(|this, _, _, cx| {
                    cx.stop_propagation();
                    this.copy_setup_instructions(cx)
                })),
        ),
        (false, true) => None,
    };
    let can_open = !included && offer.available;
    let row = action("setup-instructions-row")
        .h(px(if wide { GROUP_ROW } else { theme::HEIGHT_REGULAR }))
        .flex_none()
        .mx(px(theme::SPACE_6))
        .px(px(theme::SPACE_8))
        .flex()
        .items_center()
        .gap(px(if wide { theme::SPACE_8 } else { theme::SPACE_6 }))
        .rounded(px(theme::RADIUS_6))
        .type_sm()
        .when(can_open, |d| {
            d.hover(|s| s.bg(theme::wash_hover()))
                .tipped(if open { "Hide the change" } else { "Show the change to AGENTS.md. Nothing is added until you accept it." })
                .on_click(cx.listener(move |this, _, _, cx| match open {
                    true => this.setup_close_instructions(cx),
                    false => this.setup_preview_instructions(cx),
                }))
        })
        .child(icon(if open { Glyph::OpensBelow } else { Glyph::Right }, theme::ICON_XS, if can_open { theme::muted() } else { theme::ring() }))
        .map(|d| match wide {
            true => d.child(div().flex_1().min_w_0().flex().flex_col().child(title.type_base()).child(div().min_w_0().text_color(theme::muted()).clipped(says))),
            false => d.child(title.flex_1()),
        })
        .child(div().flex_none().text_color(color).child(state))
        .children(press.filter(|_| wide));
    let mut items = vec![row.into_any_element()];
    let mut tall = GROUP_ROW;
    if let (true, true, Some(preview)) = (open, wide, &s.instructions_preview) {
        items.push(div().flex_none().child(instructions_preview(shell, preview, cx)).into_any_element());
        // The label, the change at its tallest and the two buttons.
        tall += (preview.rows.len() as f32 * 22.).clamp(66., 320.) + 96.;
    }
    (items, tall)
}

/// The change to AGENTS.md as it would be written, with the presses that accept it or close it.
fn instructions_preview(shell: &Shell, p: &crate::onboard::Proposal, cx: &mut Context<Shell>) -> Div {
    let change = p.change();
    let body: AnyElement = match (&p.plan, &p.error, change) {
        (_, Some(why), _) => notice(Tone::Fail, "co:op could not show the change", why.clone()).into_any_element(),
        (None, None, _) => div().type_base().text_color(theme::muted()).child("Reading the change…").into_any_element(),
        (Some(_), None, None) if p.incomplete() => notice(
            Tone::Warn,
            "The full change is too large to preview",
            "AGENTS.md stays as it is. Copy the section into it yourself, in place of the marked section if it has one.",
        )
        .into_any_element(),
        (Some(_), None, None) => notice(Tone::Warn, "co:op has no change for AGENTS.md now", "The file changed since the page read it.")
            .into_any_element(),
        (Some(_), None, Some(_)) => diff_panel(shell, "setup-instructions-content", p.rows.clone(), &p.scroll, cx),
    };
    let accept = match change {
        None if p.incomplete() => button("setup-copy-instructions", "Copy the section", false)
            .on_click(cx.listener(|this, _, _, cx| this.copy_setup_instructions(cx)))
            .into_any_element(),
        Some(_) => button("setup-accept-instructions", "Accept the change", true)
            .tipped("Includes this change in the setup review. Nothing is written yet.")
            .on_click(cx.listener(|this, _, _, cx| this.setup_accept_instructions(cx)))
            .into_any_element(),
        None => idle_button("setup-accept-instructions", "Accept the change", "There is no change on screen to accept.").into_any_element(),
    };
    let cancel = button("setup-cancel-instructions", "Cancel", false)
        .tipped("Closes the preview. AGENTS.md stays out of the files to write.")
        .on_click(cx.listener(|this, _, _, cx| this.setup_close_instructions(cx)));
    div()
        .px(px(LINE_PAD))
        .pb(px(theme::SPACE_12))
        .pl(px(TEXT_X))
        .flex()
        .flex_col()
        .gap(px(theme::SPACE_12))
        .child(div().type_base().text_color(theme::muted()).child("AGENTS.md as co:op would change it"))
        .child(body)
        .child(div().flex().justify_end().gap(px(theme::SPACE_8)).child(cancel).child(accept))
}

/// Why a press that writes, commits or builds waits in a fork's folder: its setup is the checkout's.
const IN_FORK: &str = "This folder is a fork. Set up its checkout instead.";

fn in_fork(s: &Setup) -> bool {
    s.plan.as_ref().is_some_and(|p| p.fork.is_some())
}

/// The setup files the last commit lacks, with the press that commits them and nothing else.
/// `None` when the last commit holds them all, and before the files are written.
fn commit_row(s: &Setup, cx: &mut Context<Shell>) -> Option<Part> {
    let plan = s.plan.as_ref().filter(|p| p.set_up())?;
    if plan.uncommitted.is_empty() {
        return commit_problem(s).map(|(title, why)| {
            let again = button("setup-commit-replan", "Check again", false)
                .tipped("Reads the project and its last commit again.")
                .on_click(cx.listener(|this, _, _, cx| this.setup_replan(cx)));
            let line = part(Mark::Failed, "A fork starts from the last commit, so co:op checks that the setup files are in it.", vec![again.into_any_element()]);
            with_failure(line, title, why)
        });
    }
    let n = plan.uncommitted.len();
    if s.committing {
        return Some(part(Mark::Busy, "Committing the setup files…", Vec::new()));
    }
    let shown = 6;
    let them = if n == 1 { "it" } else { "them" };
    let mut lines = vec![format!("A fork starts from the last commit, so a task that runs in a fork does not have {them} yet.")];
    lines.extend(plan.uncommitted.iter().take(shown).cloned());
    if n > shown {
        lines.push(format!("and {} more", n - shown));
    }
    let commit = match in_fork(s) {
        true => idle_button("setup-commit-files", "Commit the setup files", IN_FORK).into_any_element(),
        false => button("setup-commit-files", "Commit the setup files", false)
            .tipped("One commit named “Set up co:op” with only these files. No commit hook runs. Your other changes stay as they are.")
            .on_click(cx.listener(|this, _, _, cx| this.setup_commit_files(cx)))
            .into_any_element(),
    };
    let mark = if s.commit_error.is_some() { Mark::Failed } else { Mark::Todo };
    let line = part(mark, lines.join("\n"), vec![commit]);
    Some(match commit_problem(s) {
        Some((title, why)) => with_failure(line, title, why),
        None => line,
    })
}

/// What went wrong with the setup commit: the notice's title and co:op's or Git's reason. With
/// every setup file committed, the last commit could not be read; otherwise the commit failed.
fn commit_problem(s: &Setup) -> Option<(&'static str, String)> {
    let why = s.commit_error.as_deref()?;
    match commit_unchecked(s) {
        true => Some(("co:op could not check the setup commit", why.to_string())),
        false => Some(("co:op could not commit the setup files", commit_failure(why))),
    }
}

/// Every setup file is committed, but reading the last commit failed.
fn commit_unchecked(s: &Setup) -> bool {
    s.commit_error.is_some() && s.plan.as_ref().is_some_and(|p| p.uncommitted.is_empty())
}

/// A failure under the first part of a line: the shared notice below the line's sentence and
/// buttons, across the line's width, so the line's mark stays beside its title.
fn failure_below(line: Part, title: &'static str, why: String) -> Part {
    line.below(div().pl(px(TEXT_X)).pr(px(LINE_PAD)).pb(px(theme::SPACE_12)).child(notice(Tone::Fail, title, why)).into_any_element())
}

/// A failure under a line: the shared notice with its title and the reason as it came. The
/// line's own button retries.
fn with_failure(line: Part, title: &'static str, why: String) -> Part {
    line.under(div().pt(px(theme::SPACE_8)).child(notice(Tone::Fail, title, why)).into_any_element())
}

/// What a failed setup commit says: coop's or Git's reason, then, unless the files changed under
/// it, where to look when Git could not sign the commit.
fn commit_failure(why: &str) -> String {
    if why == crate::onboard::SETUP_FILES_CHANGED {
        return why.to_string();
    }
    format!("{why}\nco:op signs this commit with your Git signing key. If Git could not sign it, check that the key is set up on this Mac, then commit the files again.")
}

/// The buttons for the commands coop names next on a line (`setup::next_actions`). `which` keeps
/// the ids of two lines apart. A command never shows in a sentence: only in the tooltip of Run the
/// fix, which runs it in a tab of the app.
fn next_buttons(which: usize, next: &[setup::NextAction], s: &Setup, w: &World, cx: &mut Context<Shell>) -> Vec<AnyElement> {
    let stopped = matches!(s.step(w), Step::GetRuntime | Step::StartRuntime);
    next.iter()
        .filter_map(|action| match action {
            setup::NextAction::CheckTools => None,
            setup::NextAction::StartApple => Some(start_apple(cx)),
            setup::NextAction::Build => {
                let why = match () {
                    _ if in_fork(s) => Some(IN_FORK),
                    _ if stopped => Some("Start the container runtime first."),
                    _ if s.prepare.is_some() || s.base.is_some() => Some("Wait for the sandbox build to finish."),
                    _ => None,
                };
                Some(match why {
                    Some(why) => idle_button(("setup-next-build", which), "Build the sandbox again", why).into_any_element(),
                    None => button(("setup-next-build", which), "Build the sandbox again", false)
                        .tipped("Builds the sandbox with its current files, then checks the tools in it.")
                        .on_click(cx.listener(|this, _, _, cx| this.setup_prepare(cx)))
                        .into_any_element(),
                })
            }
            setup::NextAction::Run(steps) => {
                let line = steps.iter().map(|argv| crate::model::shell_line(argv)).collect::<Vec<_>>().join(", then ");
                Some(match in_fork(s) {
                    true => idle_button(("setup-run-fix", which), "Run the fix", IN_FORK).into_any_element(),
                    false => {
                        let steps = steps.clone();
                        button(("setup-run-fix", which), "Run the fix", false)
                            .tipped(format!("Runs  {line}  in a tab below, in this project’s folder."))
                            .on_click(cx.listener(move |this, _, _, cx| this.setup_run_fix(steps.clone(), cx)))
                            .into_any_element()
                    }
                })
            }
        })
        .collect()
}

/// How co:op's notice about a fork's box starts: "A fork's box cannot be built until <file> is committed".
const FORK_BOX_WAITS: &str = "A fork's box cannot be built"; // text: coop init's own words

/// The file a fork's box waits for, named by co:op's notice, while a set-up project's last commit
/// lacks it (the line `fork_box_row` draws). None when nothing waits.
fn fork_box_waits(plan: &setup::Plan) -> Option<String> {
    let title = plan.notices.iter().map(|(title, _)| title).find(|title| plan.set_up() && title.starts_with(FORK_BOX_WAITS))?;
    let file = title.split_once(" until ").and_then(|(_, rest)| rest.strip_suffix(" is committed")).filter(|f| !f.is_empty());
    Some(file.unwrap_or("a file a fork’s box needs").to_string())
}

/// The title of the notice when committing .tool-versions alone failed.
const TOOL_VERSIONS_UNSAVED: &str = "co:op could not save the tool versions";

/// A file the box Dockerfile copies that the last commit lacks and setup did not write, in coop's
/// own words. Where coop can commit that file alone, the press shows it first and its preview
/// commits it; otherwise the words keep the command that commits it.
fn fork_box_row(shell: &Shell, s: &Setup, w: &World, cx: &mut Context<Shell>) -> Option<Part> {
    let plan = s.plan.as_ref().filter(|p| p.set_up())?;
    let (title, detail) = plan.notices.iter().find(|(title, _)| title.starts_with(FORK_BOX_WAITS))?.clone();
    let offered = plan.uncommitted_tool_versions.is_some();
    // The command coop names is a button: the page's own commit, or Run the fix.
    let (said, command) = detail.split_once(" Commit it: ").unwrap_or((detail.as_str(), ""));
    let detail = format!("{title}. {said}");
    let next = if offered || command.is_empty() { Vec::new() } else { setup::next_actions(&[command.to_string()]) };
    let actions = match (offered, &s.tool_versions_preview) {
        (true, None) if in_fork(s) => vec![idle_button("setup-commit-tool-versions", "Commit the tool versions", IN_FORK).into_any_element()],
        (true, None) => vec![
            button("setup-commit-tool-versions", "Commit the tool versions", false)
                .tipped("Shows the file first. Nothing is committed until you confirm.")
                .on_click(cx.listener(|this, _, _, cx| this.setup_preview_tool_versions(cx)))
                .into_any_element(),
        ],
        (false, _) => {
            let mut actions = next_buttons(1, &next, s, w, cx);
            if actions.is_empty() {
                actions.push(
                    button("setup-fork-box-replan", "Check again", false)
                        .tipped("Reads the project and its last commit again.")
                        .on_click(cx.listener(|this, _, _, cx| this.setup_replan(cx)))
                        .into_any_element(),
                );
            }
            actions
        }
        _ => Vec::new(),
    };
    // A failed commit marks the line failed, as a failed commit of the setup files does.
    let line = match &s.tool_versions_error {
        Some(why) => with_failure(part(Mark::Failed, detail, actions), TOOL_VERSIONS_UNSAVED, why.clone()),
        None => part(Mark::Problem, detail, actions),
    };
    if s.tool_versions_preview.is_none() {
        return Some(line);
    }
    let commit = match (s.committing_tool_versions, s.planning, s.tool_versions_unseen()) {
        (true, _, _) => idle_button("setup-confirm-tool-versions", "Committing…", "The commit is being made.").into_any_element(),
        (_, true, _) => {
            idle_button("setup-confirm-tool-versions", "Reading the project…", "co:op is reading the project again.").into_any_element()
        }
        (_, _, Some(why)) => idle_button("setup-confirm-tool-versions", "Commit this file", why).into_any_element(),
        _ => button("setup-confirm-tool-versions", "Commit this file", true)
            .tipped("One commit named “Add .tool-versions” with only this file. No commit hook runs.")
            .on_click(cx.listener(|this, _, _, cx| this.setup_commit_tool_versions(cx)))
            .into_any_element(),
    };
    let cancel = button("setup-cancel-tool-versions", "Cancel", false)
        .tipped("Closes the preview. Nothing is committed.")
        .on_click(cx.listener(|this, _, _, cx| this.setup_close_tool_versions(cx)));
    let says = ".tool-versions as the commit would hold it. Your other changes, staged or not, stay as they are.";
    let preview = div()
        .px(px(LINE_PAD))
        .pb(px(theme::SPACE_12))
        .pl(px(TEXT_X))
        .flex()
        .flex_col()
        .gap(px(theme::SPACE_12))
        .child(div().type_base().text_color(theme::muted()).child(says))
        .child(diff_panel(shell, "setup-tool-versions-content", s.tool_versions_rows(), &s.tool_versions_scroll, cx))
        .child(div().flex().justify_end().gap(px(theme::SPACE_8)).when(!s.committing_tool_versions, |d| d.child(cancel)).child(commit));
    Some(line.below(preview.into_any_element()))
}

// A uniform list measures only one row. The first row is a short hunk
// heading, so measure the longest line to allow horizontal scrolling.
fn widest(rows: &[DiffRow]) -> Option<usize> {
    rows.iter().enumerate().max_by_key(|(_, r)| r.text.len()).map(|(i, _)| i)
}

/// Rows of one file's change in a panel as tall as they are, up to a limit, scrolled inside.
fn diff_panel(
    shell: &Shell,
    id: &'static str,
    rows: std::sync::Arc<Vec<DiffRow>>,
    scroll: &gpui::UniformListScrollHandle,
    cx: &mut Context<Shell>,
) -> AnyElement {
    panel()
        .h(px((rows.len() as f32 * 22.).clamp(66., 320.)))
        .overflow_hidden()
        .child(diff_content(shell, id, rows, scroll, cx))
        .into_any_element()
}

fn diff_content(
    shell: &Shell,
    id: &'static str,
    rows: std::sync::Arc<Vec<DiffRow>>,
    scroll: &gpui::UniformListScrollHandle,
    cx: &Context<Shell>,
) -> Div {
    let drawn = rows.clone();
    // The change takes the wheel while it can still move that way, so the page under it stays.
    let base = scroll.0.borrow().base_handle.clone();
    let me = std::rc::Rc::as_ptr(&scroll.0) as usize;
    div()
        .size_full()
        .relative()
        .on_scroll(move |event, window, _| {
            let d = event.delta.pixel_delta(window.line_height());
            let (at, max) = (base.offset(), base.max_offset());
            let can = if d.y.abs() >= d.x.abs() {
                (d.y > px(0.) && at.y < px(-0.5)) || (d.y < px(0.) && at.y > px(0.5) - max.y)
            } else {
                (d.x > px(0.) && at.x < px(-0.5)) || (d.x < px(0.) && at.x > px(0.5) - max.x)
            };
            crate::scroll::wheel_owner(me, can, event.position);
        })
        .child(
            uniform_list(id, rows.len(), cx.processor(move |_: &mut Shell, range: std::ops::Range<usize>, _, _| {
                range.map(|i| line(&drawn[i])).collect::<Vec<_>>()
            }))
            .with_width_from_item(widest(&rows))
            .with_horizontal_sizing_behavior(gpui::ListHorizontalSizingBehavior::Unconstrained)
            .track_scroll(scroll)
            .reveals_uniform(scroll)
            .size_full(),
        )
        .child(shell.scroll(id).uniform_bar(scroll))
}

/// The check of the project's tools failed: the notice's title, and the line above it.
const TOOLS_UNCHECKED: (&str, &str) = ("co:op could not check the project’s tools", "The sandbox is built.");

/// The Sandbox line once the sandbox is built: its last phase, the check of the project's tools.
/// The line is done only when that check is. `None` for a project with no language co:op knows.
fn tool_check_part(s: &Setup, w: &World, cx: &mut Context<Shell>) -> Option<Part> {
    let plan = s.plan.as_ref().filter(|p| p.set_up() && !p.stacks.is_empty())?;
    if s.checking_tools {
        return Some(part(Mark::Busy, "Built. Checking the project’s tools: each language’s version command runs in the sandbox…", Vec::new()));
    }
    let check = s.tool_check.as_ref().or(plan.tool_check.as_ref());
    let label = "Check again";
    let stopped = matches!(s.step(w), Step::GetRuntime | Step::StartRuntime);
    let press = match stopped {
        true => idle_button("setup-check-tools", label, "Start the container runtime first.").into_any_element(),
        false => button("setup-check-tools", label, false)
            .tipped("Runs each language’s version command in the sandbox, with no network. It builds nothing and changes no file.")
            .on_click(cx.listener(|this, _, _, cx| this.setup_check_tools(cx)))
            .into_any_element(),
    };
    if let Some(why) = &s.tools_error {
        let (title, line) = TOOLS_UNCHECKED;
        return Some(failure_below(part(Mark::Failed, line, vec![press]), title, why.clone()));
    }
    let Some(check) = check else {
        // The page starts the check by itself as soon as the sandbox is ready.
        return Some(match in_fork(s) {
            true => part(Mark::Todo, "Built. The project’s tools are checked in the checkout’s setup.", Vec::new()),
            false => part(Mark::Busy, "Built. co:op checks the project’s tools in it next.", Vec::new()),
        });
    };
    let lines: Vec<String> = check.tools.iter().map(setup::tool_line).collect();
    // What coop names next for the tools the page does not fix by itself, as buttons.
    let mut actions = next_buttons(0, &setup::next_for(&check.tools), s, w, cx);
    actions.push(press);
    if check.unchecked() {
        return Some(part(Mark::Todo, format!("Built. {}", check.tools[0].reason), actions));
    }
    let head = match check.ok {
        true => ready_says(s).to_string(),
        false => "Built, but it lacks a tool this project uses.".to_string(),
    };
    if !check.fixable().is_empty() {
        let fix = match (stopped, s.prepare.is_some() || s.base.is_some()) {
            _ if in_fork(s) => idle_button("setup-fix-tools", "Fix missing tools", IN_FORK).into_any_element(),
            (true, _) => {
                idle_button("setup-fix-tools", "Fix missing tools", "Start the container runtime first.").into_any_element()
            }
            (_, true) => {
                idle_button("setup-fix-tools", "Fix missing tools", "Wait for the sandbox build to finish.").into_any_element()
            }
            _ => button("setup-fix-tools", "Fix missing tools", true)
                .tipped("Shows the files that change and the sandbox that is rebuilt. Nothing changes until you confirm.")
                .on_click(cx.listener(|this, _, _, cx| this.setup_fix_tools(cx)))
                .into_any_element(),
        };
        actions.insert(0, fix);
    }
    let mark = if check.ok { Mark::Done } else { Mark::Failed };
    Some(part(mark, std::iter::once(head).chain(lines).collect::<Vec<_>>().join("\n"), actions))
}

/// What the Sandbox line says when it is built and checked: whether a task can start in it.
fn ready_says(s: &Setup) -> &'static str {
    // The image alone does not start a task: a shallow clone is refused before any agent runs.
    if s.plan.as_ref().is_some_and(|p| p.history_unreadable) {
        "Built and checked. A task can run once the full Git history is here."
    } else {
        "Built and checked. The first task starts at once."
    }
}

/// The line above a failed fix's notice: which tools were being added. The notice says what failed.
fn fix_stopped(names: &str) -> String {
    format!("Adding {names} stopped.")
}

/// The Sandbox line while the repair of its missing tools runs, at each of its stages: the
/// changes for a yes, the writing, the rebuild with its progress, the check after it, and where
/// it stopped.
fn fix_part(shell: &Shell, s: &Setup, w: &World, fix: &ToolFix, check: Option<&setup::ToolCheck>, cx: &mut Context<Shell>) -> Part {
    let names = setup::list(&fix.tools);
    let close = |label: &'static str, cx: &mut Context<Shell>| {
        button("setup-close-fix", label, false)
            .tipped("Closes this. Check again stays on the line.")
            .on_click(cx.listener(|this, _, _, cx| this.setup_close_fix(cx)))
            .into_any_element()
    };
    match fix.stage {
        FixStage::Planning => part(Mark::Busy, format!("Adding {names}: working out which files change…"), Vec::new()),
        FixStage::Applying => part(Mark::Busy, format!("Adding {names}: changing the files…"), Vec::new()),
        FixStage::Building => {
            let step = s.prepare_progress();
            let waits = format!("Adding {names}: a sandbox build that started earlier is running. When it ends, co:op builds again with the changed files.");
            let took = ran(s.prepare_at);
            let detail = match step {
                _ if fix.waits => waits,
                Some((n, of)) => format!("Adding {names}: step\u{a0}{n} of\u{a0}{of}{took}. Then co:op checks the tools in the sandbox."),
                None => format!("Adding {names}: starting{took}. Then co:op checks the tools in the sandbox."),
            };
            let show = crate::controls::quiet_link("setup-show-prepare", "Show the build", ButtonSize::REGULAR)
                .on_click(cx.listener(|this, _, _, cx| this.setup_show_prepare(cx)))
                .into_any_element();
            let mut actions = vec![show];
            if s.prepare.is_some() {
                actions.push(stop_build(2, false, shell, cx));
            }
            part(Mark::Busy, detail, actions).under(progress_bar(step))
        }
        FixStage::Checking => part(Mark::Busy, format!("Adding {names}: the sandbox is rebuilt. Checking the tools in it…"), Vec::new()),
        FixStage::Failed => {
            let (title, why) = fix.note.clone().unwrap_or(("The tools were not added", String::new()));
            // What coop named next for a tool the check after the rebuild did not find.
            let mut actions = next_buttons(2, &fix.next, s, w, cx);
            if fix.retry_build {
                actions.push(
                    button("setup-show-prepare", "Show the output", false)
                        .on_click(cx.listener(|this, _, _, cx| this.setup_show_prepare_output(cx)))
                        .into_any_element(),
                );
                actions.push(
                    button("setup-fix-build", "Try again", false)
                        .tipped("Builds the sandbox again, then checks the tools.")
                        .on_click(cx.listener(|this, _, _, cx| this.setup_fix_build(cx)))
                        .into_any_element(),
                );
            }
            actions.push(close("Close", cx));
            failure_below(part(Mark::Failed, fix_stopped(&names), actions), title, why)
        }
        FixStage::Review => {
            let missing = |c: &setup::ToolCheck| c.fixable().iter().map(|t| format!("{}: missing", t.name)).collect();
            let lines: Vec<String> = check.map(missing).unwrap_or_default();
            // The build command is the one coop names once the files are changed, so it is named
            // when it runs; before that only the network mode it builds for is known.
            let network = s.check.as_ref().map(|c| c.network.as_str()).filter(|n| !n.is_empty());
            let from = fix.dockerfile().map(|file| format!(" from {file}")).unwrap_or_default();
            let mode = match network {
                Some(network) => format!("the build for its {network} network mode"),
                None => "the build for its network mode, which co:op has not reported yet".into(),
            };
            let image = format!("Then the sandbox is rebuilt{from} with {mode}, and the tools are checked in it.");
            let says = "These files change. Your other files stay as they are.";
            let panel = div()
                .px(px(LINE_PAD))
                .pb(px(theme::SPACE_12))
                .pl(px(TEXT_X))
                .flex()
                .flex_col()
                .gap(px(theme::SPACE_12))
                .children(fix.note.clone().map(|(title, why)| notice(Tone::Warn, title, why)))
                .child(div().type_base().text_color(theme::muted()).child(says))
                .children(fix.plan.as_ref().map(|plan| {
                    // As tall as the longer of the list and the open file, up to the setup review's height.
                    let tall = (plan.files().count() as f32 * 28. + 12.).max(fix.rows.len() as f32 * 22.).clamp(120., 380.);
                    let shown = Shown { path: fix.open_file.as_deref(), rows: fix.rows.clone(), scroll: &fix.scroll, unfolded: &fix.unfolded };
                    let press = (Shell::setup_fix_show_file as fn(&mut Shell, &str, &mut Context<Shell>), Shell::setup_fix_toggle_group as fn(&mut Shell, setup::Purpose, &mut Context<Shell>));
                    change_viewer(shell, "setup-fix-content", plan, shown, press, Vec::new(), cx).h(px(tall))
                }))
                .child(div().type_base().text_color(theme::body()).child(image));
            // A change waiting for the answer below the list, not a problem of its own.
            let detail = std::iter::once(format!("Add {names} to the sandbox.")).chain(lines).collect::<Vec<_>>().join("\n");
            part(Mark::Todo, detail, Vec::new()).below(panel.into_any_element())
        }
    }
}

/// The Sandbox line's first phase on a Mac that has no co:op image: its build, which a sign-in
/// needs too. `None` when the Mac had the image or this page built it.
fn image_part(shell: &Shell, s: &Setup, cx: &mut Context<Shell>) -> Option<Part> {
    if !s.base_started {
        return None;
    }
    // Between the image's build and the network's, nothing runs for a moment: still building.
    if s.base.is_some() || (!s.base_failed && !s.base_network) {
        let step = s.base_progress();
        let took = ran(s.base_at);
        // Says outright that a build runs, and that nobody asked for it: it starts with the page.
        let first = "co:op builds its own client image now, so a sign-in and the first task do not wait for it. The first build downloads several gigabytes and can take 15 minutes or more.";
        let detail = match step {
            Some((n, of)) => format!("Building the client image: step\u{a0}{n} of\u{a0}{of}{took}. {first}"),
            None if s.base_network => format!("Building the network filter’s images and checking that the filter works on this Mac{took}. This can take a few minutes."),
            None => format!("Building the client image{took}. {first}"),
        };
        let show = crate::controls::quiet_link("setup-show-build", "Show the build", ButtonSize::REGULAR)
            .on_click(cx.listener(|this, _, _, cx| this.setup_show_build(cx)));
        let mut actions = vec![show.into_any_element()];
        if s.base.is_some() {
            actions.push(stop_build(0, true, shell, cx));
        }
        return Some(part(Mark::Busy, detail, actions).under(progress_bar(step)));
    }
    let output = || {
        button("setup-show-build", "Show the output", false).on_click(cx.listener(|this, _, _, cx| this.setup_show_build(cx))).into_any_element()
    };
    if s.base_failed && s.base_stopped {
        return Some(part(
            Mark::Todo,
            "You stopped the client image’s build. A sign-in or the first task also builds it.",
            vec![
                output(),
                button("setup-build-again", "Start again", false)
                    .on_click(cx.listener(|this, _, _, cx| this.setup_build_again(cx)))
                    .into_any_element(),
            ],
        ));
    }
    if s.base_failed {
        return Some(part(
            Mark::Failed,
            "The client image build failed. Its output says why. A sign-in or the first task builds it too.",
            vec![
                output(),
                button("setup-build-again", "Try again", false)
                    .on_click(cx.listener(|this, _, _, cx| this.setup_build_again(cx)))
                    .into_any_element(),
            ],
        ));
    }
    None
}

/// The label of the press that builds the project's sandbox, on its line and in the footer alike.
fn prepare_label(s: &Setup) -> &'static str {
    match () {
        _ if s.needs_build_approval() => "Approve and build",
        _ if s.prepare_failed && s.prepare_stopped => "Start again",
        _ if s.prepare_failed => "Try again",
        _ => "Prepare the sandbox",
    }
}

/// The Sandbox line: its phases one after another (the base image, the project's image, the
/// check of its tools), each with its own sentence and the one progress bar. It is done only
/// when the tools are checked.
fn sandbox_part(shell: &Shell, s: &Setup, w: &World, cx: &mut Context<Shell>) -> Part {
    if let Some(base) = image_part(shell, s, cx) {
        return base;
    }
    if let Some(fix) = &s.fix {
        let check = s.tool_check.as_ref().or(s.plan.as_ref().and_then(|p| p.tool_check.as_ref()));
        return fix_part(shell, s, w, fix, check, cx);
    }
    // A built image still starts no box of a service whose files are not on this Mac.
    let missing = w.projects.iter().find(|p| p.path == s.dir).and_then(|p| p.policy.as_ref()).map(|pol| pol.missing_files.as_slice());
    if let Some(missing) = missing.filter(|m| !m.is_empty() && s.sandbox_ready()) {
        let mut lines = vec!["Built, but files of the project’s services are missing.".to_string()];
        lines.extend(missing.iter().map(|(service, path)| format!("Service {service} needs {path}.")));
        lines.push("Create them on this Mac. No box that uses the service starts until then.".into());
        let show = button("setup-show-folder", "Show the folder", false)
            .tipped("Shows the project’s folder in Finder. co:op does not create the files.")
            .on_click(cx.listener(|this, _, _, cx| {
                if let Some(dir) = this.setup.as_ref().map(|s| s.dir.clone()) {
                    this.reveal(&dir, cx);
                }
            }));
        return part(Mark::Problem, lines.join("\n"), vec![show.into_any_element()]);
    }
    if s.sandbox_ready() {
        // A project with no dev server command is offered its preview once its sandbox is ready.
        let preview = w
            .projects
            .iter()
            .find(|p| p.path == s.dir && !p.dev_server)
            .map(|p| super::preview::set_up_button(crate::controls::ButtonSize::REGULAR, &p.name, cx).into_any_element());
        return tool_check_part(s, w, cx).unwrap_or_else(|| part(Mark::Done, ready_says(s), preview.into_iter().collect()));
    }
    if s.reviewed_build.is_some() && !s.prepare_failed {
        return part(Mark::Busy, "Sandbox: co:op builds the reviewed toolchain as soon as the runtime is ready.", Vec::new());
    }
    if s.confirming {
        return part(Mark::Busy, "Sandbox: the build ended. co:op checks that a run starts in it.", Vec::new());
    }
    if s.prepare.is_some() {
        let show = crate::controls::quiet_link("setup-show-prepare", "Show the build", ButtonSize::REGULAR)
            .on_click(cx.listener(|this, _, _, cx| this.setup_show_prepare(cx)));
        let step = s.prepare_progress();
        let took = ran(s.prepare_at);
        let says = "co:op builds the image agents run in and checks its network rules. The first time downloads several gigabytes.";
        let detail = match step {
            Some((n, of)) => format!("Sandbox: step\u{a0}{n} of\u{a0}{of}{took}. {says}"),
            None => format!("Sandbox: starting{took}. {says}"),
        };
        let actions = vec![show.into_any_element(), stop_build(1, false, shell, cx)];
        return part(Mark::Busy, detail, actions).under(progress_bar(step));
    }
    let stopped = s.prepare_failed && s.prepare_stopped;
    let detail = if stopped {
        "You stopped the build."
    } else if s.prepare_failed {
        "The sandbox was not built. Review the build inputs, then try again."
    } else if s.needs_build_approval() {
        "Building approves this project’s Dockerfile and build inputs. Review them first."
    } else {
        "co:op builds the image agents run in, then checks the project’s tools in it. The first time downloads several gigabytes and can take 15 minutes or more."
    };
    // The build needs the runtime and the project's files. It does not need an account.
    let why = match s.step(w) {
        _ if in_fork(s) => Some(IN_FORK),
        Step::GetRuntime | Step::StartRuntime => Some("Start the container runtime first."),
        _ if s.plan.as_ref().is_some_and(|p| p.set_up()) => None,
        _ => Some("Available once the project files are written."),
    };
    let label = prepare_label(s);
    let press = match why {
        None => button("setup-prepare", label, false).on_click(cx.listener(|this, _, _, cx| this.setup_prepare(cx))).into_any_element(),
        Some(why) => idle_button("setup-prepare", label, why).into_any_element(),
    };
    part(if s.prepare_failed && !stopped { Mark::Failed } else { Mark::Todo }, detail, vec![press])
}

/// The files setup writes: what to choose, the list, and the open file's content.
fn review(shell: &Shell, s: &Setup, cx: &mut Context<Shell>) -> Option<Div> {
    let plan = s.plan.as_ref().filter(|p| s.reviewing && p.ready && s.writes(p))?;
    let wide = s.open_file.is_none();
    let (head, head_tall) = instructions_item(shell, s, wide, cx);
    let shown = Shown { path: s.open_file.as_deref(), rows: s.open_rows(), scroll: &s.scroll, unfolded: &s.unfolded };
    let press = (Shell::setup_show_file as fn(&mut Shell, &str, &mut Context<Shell>), Shell::setup_toggle_group as fn(&mut Shell, setup::Purpose, &mut Context<Shell>));
    let viewer = change_viewer(shell, "setup-content", plan, shown, press, head, cx);
    // With no file open the list is the whole panel, as tall as its rows up to the diff's height.
    let tall = match &s.open_file {
        Some(_) => 380.,
        None => {
            let files: usize = plan.groups().iter().filter(|(p, _)| s.unfolded.contains(p)).map(|(_, files)| files.len()).sum();
            (plan.groups().len() as f32 * GROUP_ROW + files as f32 * theme::HEIGHT_REGULAR + 2. * theme::SPACE_6 + 2.).min(380.) + head_tall
        }
    };
    let services = plan.services_available.iter().enumerate().map(|(i, service)| {
        let (on, service) = (plan.services.contains(service), service.clone());
        let label = match service.as_str() {
            "postgres" => "PostgreSQL".to_string(),
            "mysql" => "MySQL".to_string(),
            "mariadb" => "MariaDB".to_string(),
            "mongodb" => "MongoDB".to_string(),
            "redis" => "Redis".to_string(),
            "valkey" => "Valkey".to_string(),
            "memcached" => "Memcached".to_string(),
            "rabbitmq" => "RabbitMQ".to_string(),
            "opensearch" => "OpenSearch".to_string(),
            "mailpit" => "Mailpit".to_string(),
            other => other.to_string(),
        };
        toggle_chip(("setup-service", i), label, None, on, theme::cyan())
            .on_click(cx.listener(move |this, _, _, cx| this.setup_toggle_service(&service, cx)))
    });
    let checked = plan.groups().iter().any(|(p, _)| *p == setup::Purpose::Check);
    let effects: Vec<&setup::Effect> = plan.effects.iter().filter(|e| !(checked && e.kind == "git_config")).collect();
    // What a choice is for is behind the mark beside its label: the chips say enough by themselves.
    let choice = |label: &'static str, hint: &'static str, chips: Vec<AnyElement>| {
        div()
            .flex()
            .items_center()
            .gap(px(theme::SPACE_12))
            .child(
                div()
                    .id(label)
                    .w(px(84.))
                    .flex_none()
                    .flex()
                    .items_center()
                    .gap(px(theme::SPACE_6))
                    .type_base()
                    .font_weight(FontWeight::MEDIUM)
                    .text_color(theme::body())
                    .tooltip(fact_tip(move || Facts::from_lines(hint)))
                    .map(|d| crate::controls::Carded::carded(d, hint))
                    .child(label)
                    .child(icon(Glyph::Info, theme::ICON_XS, theme::muted())),
            )
            .child(div().flex_1().min_w_0().flex().flex_wrap().gap(px(theme::SPACE_6)).children(chips))
    };
    Some(
        div()
            .flex()
            .flex_col()
            .gap(px(theme::SPACE_12))
            .child(
                panel()
                    .p(px(theme::PAD_CARD))
                    .flex()
                    .flex_col()
                    .gap(px(theme::SPACE_12))
                    // The groups below say what setup adds. A plan that changes no file says so here.
                    .when(plan.groups().is_empty(), |d| d.child(div().type_lg().font_weight(FontWeight::MEDIUM).text_color(theme::text()).child(plan.summary())))
                    .child(choice(
                        "Services",
                        "co:op starts these beside the sandbox for your agents.\nTurn one off if the project has its own.\nAdd or remove one later: ask the Super Agent or edit .agent/compose.yml.\nPublish a port to use one from your Mac too.",
                        services.map(|c| c.into_any_element()).collect(),
                    ))
                    .when_some(s.build_offer(), |d, (_, pins)| {
                        d.child(div().type_base().text_color(theme::body())
                            .child("This also approves the generated Dockerfile and these .tool-versions for a build with ordinary network access."))
                            .child(div().font_family(MONO).type_sm().child(pins.trim_end().to_string()))
                    })
                    // A change outside the files that no group below already states, as what it
                    // does; coop's words, with the paths and settings, are in the tooltip. The commit
                    // check's Git setting is stated by its group.
                    .children(effects.iter().enumerate().map(|(i, e)| {
                        div()
                            .id(("setup-effect", i))
                            .flex()
                            .gap(px(theme::SPACE_8))
                            .type_base()
                            .text_color(theme::body())
                            .tipped(e.detail.clone())
                            .child(div().text_color(theme::muted()).child("+"))
                            .child(e.outcome().to_string())
                    })),
            )
            // What the box cannot build has its own line in the list above.
            .children(
                plan.notices
                    .iter()
                    .filter(|(title, _)| !title.starts_with("Agents cannot build"))
                    // The offer for the kept AGENTS.md has its own line there too, with a button.
                    .filter(|(title, _)| !(plan.instructions.is_some() && title == "co:op kept your AGENTS.md"))
                    .map(|(title, detail)| notice(Tone::Warn, title.clone(), detail.clone())),
            )
            .child(viewer.h(px(tall))),
    )
}

/// The file a change viewer shows: its path in the plan, its lines and their scroll, and the
/// groups of files unfolded besides the one that holds it.
struct Shown<'a> {
    path: Option<&'a str>,
    rows: std::sync::Arc<Vec<DiffRow>>,
    scroll: &'a gpui::UniformListScrollHandle,
    unfolded: &'a std::collections::BTreeSet<setup::Purpose>,
}

/// A plan's files, folded under what they are for, beside the change of the one that is open. While
/// no file is open the list is the whole panel and each group says what it is for. The setup review and the tool fix's review both show
/// their files with it. `id` names this viewer's content; its list and rows take their ids from
/// it. `pick` opens the file pressed in the list, and `fold` folds or unfolds a group.
fn change_viewer(
    shell: &Shell,
    id: &'static str,
    plan: &setup::Plan,
    shown: Shown,
    (pick, fold): (fn(&mut Shell, &str, &mut Context<Shell>), fn(&mut Shell, setup::Purpose, &mut Context<Shell>)),
    head: Vec<AnyElement>,
    cx: &mut Context<Shell>,
) -> Div {
    let Shown { path: open, rows, scroll, unfolded } = shown;
    // No file is open: the list is the whole panel, and each group says what it is for.
    let wide = open.is_none();
    let groups = plan.groups();
    let agents = plan.agents.len();
    // Rows of the caller's own come first, such as the offer for AGENTS.md.
    let mut items: Vec<AnyElement> = head;
    for (g, (purpose, files)) in groups.iter().enumerate() {
        let purpose = *purpose;
        let unfold = unfolded.contains(&purpose) || files.iter().any(|c| open == Some(c.path.as_str()));
        let title = div().min_w_0().font_weight(FontWeight::MEDIUM).text_color(theme::text()).clipped(purpose.title(agents));
        items.push(
            action(SharedString::from(format!("{id}-group-{g}")))
                .h(px(if wide { GROUP_ROW } else { theme::HEIGHT_REGULAR }))
                .flex_none()
                .mx(px(theme::SPACE_6))
                .px(px(theme::SPACE_8))
                .flex()
                .items_center()
                .gap(px(if wide { theme::SPACE_8 } else { theme::SPACE_6 }))
                .rounded(px(theme::RADIUS_6))
                .hover(|s| s.bg(theme::wash_hover()))
                .type_sm()
                .tipped(if unfold { "Collapse these files" } else { "Expand these files" })
                .on_click(cx.listener(move |this, _, _, cx| fold(this, purpose, cx)))
                .child(icon(if unfold { Glyph::OpensBelow } else { Glyph::Right }, theme::ICON_XS, theme::muted()))
                .map(|d| match wide {
                    true => d.child(
                        div()
                            .flex_1()
                            .min_w_0()
                            .flex()
                            .flex_col()
                            .child(title.type_base())
                            .child(div().min_w_0().text_color(theme::muted()).clipped(purpose.says())),
                    ),
                    false => d.child(title.flex_1()),
                })
                .child(div().flex_none().text_color(theme::muted()).child(setup::count(files.len(), "file")))
                .into_any_element(),
        );
        if !unfold {
            continue;
        }
        for (i, c) in files.iter().enumerate() {
            let on = open == Some(c.path.as_str());
            let path = c.path.clone();
            let (dir, name) = match c.path.rsplit_once('/') {
                Some((dir, name)) => (format!("{dir}/"), name.to_string()),
                None => (String::new(), c.path.clone()),
            };
            let what = match (c.kind.as_str(), c.changes) {
                ("link", _) => ("link", theme::muted()),
                (_, true) => ("changed", theme::warning()),
                _ => ("new", theme::success()),
            };
            items.push(
                action(SharedString::from(format!("{id}-file-{g}-{i}")))
                    .h(px(theme::HEIGHT_REGULAR))
                    .flex_none()
                    .mx(px(theme::SPACE_6))
                    .pl(px(theme::SPACE_28))
                    .pr(px(theme::SPACE_8))
                    .flex()
                    .items_center()
                    .gap(px(theme::SPACE_8))
                    .rounded(px(theme::RADIUS_6))
                    .when(on, |d| d.bg(theme::wash_selected()))
                    .hover(|s| s.bg(theme::wash_hover()))
                    .font_family(MONO)
                    .type_sm()
                    .child(
                        div()
                            .flex_1()
                            .min_w_0()
                            .flex()
                            .overflow_hidden()
                            .whitespace_nowrap()
                            .child(div().flex_shrink(1.).min_w_0().text_color(theme::muted()).clipped_as(dir, c.path.clone()))
                            .child(div().flex_none().text_color(theme::text()).child(name)),
                    )
                    .child(
                        div()
                            .flex_none()
                            .font_family(theme::SANS)
                            .type_xs()
                            .font_weight(FontWeight::MEDIUM)
                            .text_color(what.1)
                            .child(what.0),
                    )
                    .on_click(cx.listener(move |this, _, _, cx| pick(this, &path, cx)))
                    .into_any_element(),
            );
        }
    }
    let list = div()
        .id(SharedString::from(format!("{id}-files")))
        .map(|d| if wide { d.flex_1().min_w_0() } else { d.w(px(330.)).flex_none().border_r_1().border_color(theme::rule()) })
        .h_full()
        .overflow_y_scroll()
        .py(px(theme::SPACE_6))
        .flex()
        .flex_col()
        .children(items)
        // With its own place the list takes the wheel alone until its end, and the page under it stays.
        .scrolled(&shell.scroll(&format!("{id}-files")));
    let shown = plan.files().find(|c| open == Some(c.path.as_str()));
    let content: AnyElement = match shown {
        Some(c) if c.kind == "link" => {
            empty(&format!("A link to {}", c.target), "It keeps one copy of the instructions for every agent.").into_any_element()
        }
        Some(c) if c.after.is_none() => empty("This file is not text", &c.path).into_any_element(),
        Some(_) if !rows.is_empty() => diff_content(shell, id, rows, scroll, cx).into_any_element(),
        Some(_) => empty("Choose a file", "").into_any_element(),
        None => return panel().overflow_hidden().flex().child(list),
    };
    panel().overflow_hidden().flex().child(list).child(div().flex_1().min_w_0().h_full().child(content))
}

/// How tall a group's row is while no file is open: its name over what it is for.
const GROUP_ROW: f32 = 48.;

/// One line of a file's content, drawn as the review page draws a diff line.
fn line(r: &DiffRow) -> AnyElement {
    // The measured row can have more UTF-8 bytes but fewer glyphs than a
    // different line. Reserve a monospace cell per byte plus the gutter.
    let base = div()
        .h(px(22.))
        .w_full()
        .min_w(px(64. + r.text.len() as f32 * 8.))
        .flex()
        .items_center()
        .font_family(MONO)
        .type_sm()
        .whitespace_nowrap()
        .overflow_hidden();
    let number = |n: Option<u32>| {
        div()
            .w(px(44.))
            .flex_none()
            .pr(px(theme::SPACE_8))
            .text_align(gpui::TextAlign::Right)
            .text_color(theme::faint())
            .child(n.map(|n| n.to_string()).unwrap_or_default())
    };
    match r.kind {
        RowKind::File => base.into_any_element(),
        RowKind::Hunk => super::review::hunk_row(base.id(gpui::SharedString::from(r.text.clone())), &r.text, true).into_any_element(),
        RowKind::Note => base.px(px(14.)).font_family(theme::SANS).text_color(theme::muted()).child(shown_line(&r.text).into_owned()).into_any_element(), // scale: on hunk_row's edge
        kind => {
            let (bg, sign) = match kind {
                RowKind::Add => (alpha(theme::success(), 0.09), "+"),
                RowKind::Del => (alpha(theme::danger(), 0.10), "−"),
                _ => (gpui::transparent_black(), ""),
            };
            base.bg(bg)
                .child(number(r.new.or(r.old)))
                .child(
                    div()
                        .w(px(16.))
                        .flex_none()
                        .text_color(if kind == RowKind::Add { theme::success() } else { theme::danger() })
                        .child(sign),
                )
                .child(div().text_color(if kind == RowKind::Context { theme::body() } else { theme::text() }).child(super::review::code_text(&r.text).0))
                .into_any_element()
        }
    }
}

/// The one button that does the next thing, and what it leaves for later.
fn footer(s: &Setup, w: &World, cx: &mut Context<Shell>) -> Div {
    if s.fix.as_ref().is_some_and(|f| f.stage == FixStage::Review) {
        return div()
            .flex()
            .justify_end()
            .gap(px(theme::SPACE_8))
            .child(HERO.button("setup-close-fix", "Cancel", false).on_click(cx.listener(|this, _, _, cx| this.setup_close_fix(cx))))
            .child(
                HERO.button("setup-confirm-fix", "Change the files and rebuild", true)
                    .tipped("Writes exactly these changes, rebuilds the sandbox, then checks the tools.")
                    .on_click(cx.listener(|this, _, _, cx| this.setup_confirm_fix(cx))),
            );
    }
    let step = s.step(w);
    let primary: AnyElement = match step {
        Step::Reading => {
            HERO.idle("setup-next", "Reading the project…", "co:op is reading the folder.").into_any_element()
        }
        Step::InstallGit => {
            HERO.button("setup-next", "Install Git", true).on_click(cx.listener(|this, _, _, cx| this.setup_install_git(cx))).into_any_element()
        }
        Step::CreateRepository => HERO.button("setup-next", "Create a repository", true)
            .on_click(cx.listener(|this, _, _, cx| this.setup_create_repository(cx)))
            .into_any_element(),
        Step::StartRuntime if s.check.as_ref().is_some_and(|check| check.runtime_name == "container") => {
            HERO.button("setup-next", "Start Apple Container", true)
                .on_click(cx.listener(|this, _, _, cx| this.setup_start_apple(cx)))
                .into_any_element()
        }
        // The same label and page as the line's own button.
        Step::GetRuntime
            if s.check.as_ref().is_some_and(|check| check.runtime_name == "container")
                || w.runtime_issue == Some(RuntimeIssue::MissingContainer) =>
        {
            HERO.button("setup-next", "Get Apple Container", true)
                .on_click(cx.listener(|_, _, _, cx| cx.open_url(APPLE_RELEASES)))
                .into_any_element()
        }
        // Which runtime to get is the person's choice: the footer moves to the line's buttons.
        Step::GetRuntime => choose_runtime(cx),
        Step::StartRuntime => match setup::runtime_app() {
            Some((name, _)) => HERO.button("setup-next", format!("Start {name}"), true)
                .on_click(cx.listener(|this, _, _, cx| this.setup_start_runtime(cx)))
                .into_any_element(),
            None => choose_runtime(cx),
        },
        Step::Connect if s.sign_in_waits() => {
            HERO.idle("setup-next", "Building the sandbox…", "The sign-in runs in a box. It is ready when the build above ends.")
                .into_any_element()
        }
        Step::Connect => match &s.login {
            Some((agent, _)) => {
                let agent = agent.clone();
                HERO.button("setup-next", "Show the sign-in", false)
                    .tipped("Opens the panel of the sign-in that is running.")
                    .on_click(cx.listener(move |this, _, _, cx| this.setup_connect(&agent, cx)))
                    .into_any_element()
            }
            None => {
                let first = s
                    .plan
                    .as_ref()
                    .and_then(|p| p.agents_available.iter().find(|a| *a == "claude").or(p.agents_available.first()).cloned())
                    .unwrap_or_else(|| "claude".into());
                HERO.button("setup-next", "Sign in to an account", true)
                    .tipped(format!("Signs in to {}. The other agents are on the line above.", setup::agent_name(&first)))
                    .on_click(cx.listener(move |this, _, _, cx| this.setup_connect(&first, cx)))
                    .into_any_element()
            }
        },
        // A fork's folder is set up through its checkout, which the Git line opens.
        Step::Write | Step::Prepare | Step::Open if in_fork(s) => {
            let label = match step {
                Step::Write => "Commit the files",
                Step::Prepare => prepare_label(s),
                _ => "Open the project",
            };
            HERO.idle("setup-next", label, IN_FORK).into_any_element()
        }
        Step::Write if s.plan_error.is_some() => {
            HERO.button("setup-next", "Try again", true).on_click(cx.listener(|this, _, _, cx| this.setup_replan(cx))).into_any_element()
        }
        Step::Write if s.applying || s.planning => {
            HERO.idle("setup-next", "Working…", "co:op is reading or writing the project files.").into_any_element()
        }
        // The files are written only after they were on screen.
        Step::Write if !s.reviewing => {
            HERO.button("setup-next", "Review the files", true).on_click(cx.listener(|this, _, _, cx| this.setup_review(cx))).into_any_element()
        }
        Step::Write if s.instructions_preview.is_some() => {
            HERO.idle("setup-next", "Review the agent instructions", "Accept or cancel the preview first.").into_any_element()
        }
        Step::Write => {
            let review = s.review_action();
            let builds = review.as_ref().is_some_and(|r| r.build.is_some());
            let label = if builds { "Commit the files and build" } else { "Commit the files" };
            // The press commits too (`--apply --commit-changes`), so the words say it.
            let does = if builds {
                "Writes the files listed above into the project folder and commits only those files. Your other changes stay uncommitted. Then builds the sandbox."
            } else {
                "Writes the files listed above into the project folder and commits only those files. Your other changes stay uncommitted."
            };
            HERO.button("setup-next", label, true)
                .tipped(does)
                .on_click(cx.listener(move |this, _, _, cx| {
                    if let Some(review) = &review {
                        this.setup_apply(Some(review), cx);
                    }
                }))
                .into_any_element()
        }
        Step::Prepare if s.prepare.is_some() || s.reviewed_build.is_some() || s.confirming => {
            HERO.idle("setup-next", "Preparing…", "The sandbox is being built. You can open the project meanwhile.")
                .into_any_element()
        }
        Step::Prepare => {
            HERO.button("setup-next", prepare_label(s), true).on_click(cx.listener(|this, _, _, cx| this.setup_prepare(cx))).into_any_element()
        }
        Step::Open => HERO.button("setup-next", "Open the project", !s.fix_tools_offered(w))
            .on_click(cx.listener(|this, _, window, cx| this.setup_finish(window, cx)))
            .into_any_element(),
    };
    div()
        .flex()
        .items_center()
        .gap(px(theme::SPACE_8))
        // Nothing is left to work out once the files are written.
        .when(!s.plan.as_ref().is_some_and(|p| p.done()), |d| d.child(
            {
                let copied = s.prompt_copied.is_some_and(|at| at.elapsed() < crate::onboard::PROMPT_COPIED);
                link("setup-prompt")
                    .tipped("For a project with an unusual build: copies a prompt for a coding agent you already use. The agent works out the setup and shows it to you in the same preview.")
                    .child(icon(Glyph::Copy.at(if copied { State::Done } else { State::Rest }), theme::ICON_SM, theme::cyan()))
                    .child(if copied { "Copied" } else { "Copy a setup prompt for your agent" })
                    .on_click(cx.listener(|this, _, _, cx| this.copy_setup_prompt(cx)))
            },
        ))
        .child(div().flex_1())
        // Until the files are written, setup can be left with nothing changed.
        .when(matches!(step, Step::Write) && !s.applying && !in_fork(s), |d| {
            d.child(
                HERO.button("setup-cancel", "Cancel", false)
                    .tipped("Leaves setup. Nothing is written.")
                    .on_click(cx.listener(|this, _, _, cx| this.setup_close(cx))),
            )
        })
        // Once the files are there the project works; preparing the sandbox can wait for the first task.
        .when(matches!(step, Step::Prepare) && !in_fork(s), |d| {
            d.child(HERO.button("setup-skip", "Open the project", false).on_click(cx.listener(|this, _, window, cx| this.setup_finish(window, cx))))
        })
        .child(primary)
}

/// The page's widest. It keeps this width in every stage, so no line moves when the files open;
/// a narrower window narrows it.
const PAGE_WIDTH: f32 = 1040.;

/// Where the open file list is among the children of the setup page.
pub const FILES_ITEM: usize = 1;

/// The move to the open file list, made in the paint step of a frame, when this frame's layout of
/// the page is known: the first frame that has laid the list out moves the page, once.
fn reveal_files_step(s: &Setup, handle: &gpui::ScrollHandle) -> gpui::Canvas<()> {
    let (pending, handle) = (s.reveal_files.clone(), handle.clone());
    let step = move |_: gpui::Bounds<gpui::Pixels>, _: (), window: &mut gpui::Window, _: &mut gpui::App| {
        let laid_out = handle.bounds_for_item(FILES_ITEM).zip(handle.bounds_for_item(0)).map(|(files, first)| f32::from(files.top() - first.top()));
        if let Some(y) = files_reveal(&pending, laid_out, f32::from(handle.max_offset().y)) {
            handle.set_offset(gpui::point(handle.offset().x, px(y)));
            // This frame is drawn already: the next one shows the page moved.
            window.on_next_frame(|window, _| window.refresh());
        }
    };
    gpui::canvas(|_, _, _| {}, step).absolute().size_0()
}

/// One frame's part of the move to the file list: while the move waits and the list is laid out
/// (`laid_out`: how far below the page's first child it starts), the page's offset that brings
/// it to the top, as far as the page scrolls (`max`), and the move is done. Otherwise none: a
/// frame that has not laid the list out leaves the move waiting for the next.
pub fn files_reveal(pending: &std::cell::Cell<bool>, laid_out: Option<f32>, max: f32) -> Option<f32> {
    if !pending.get() {
        return None;
    }
    let below = laid_out?;
    pending.set(false);
    Some((-below).max(-max).min(0.))
}

fn page(shell: &Shell, s: &Setup, w: &World, cx: &mut Context<Shell>) -> Div {
    let home = std::env::var("HOME").unwrap_or_default();
    let shown = match s.dir.strip_prefix(&home) {
        Some(rest) if !home.is_empty() => format!("~{rest}"),
        _ => s.dir.clone(),
    };
    let found = s.plan.as_ref().map(setup::found).unwrap_or_default();
    // The file review holds the AGENTS.md offer while it is open.
    let reviewing = s.reviewing && s.plan.as_ref().is_some_and(|p| p.ready && s.writes(p));
    let body = div()
        .w_full()
        .max_w(px(PAGE_WIDTH))
        .flex()
        .flex_col()
        .gap(px(theme::SPACE_16))
        .child(
            div()
                .flex()
                .items_center()
                .gap(px(theme::SPACE_8))
                .child(
                    icon_button(
                        "setup-back",
                        Glyph::Left,
                        if s.base.is_some() || s.prepare.is_some() {
                            "Back. Nothing more is written. The build keeps running in the bottom bar’s background work."
                        } else {
                            "Back. Nothing more is written."
                        },
                    )
                        .on_click(cx.listener(|this, _, _, cx| this.setup_close(cx))),
                )
                .child(
                    div()
                        .flex_1()
                        .min_w_0()
                        .flex()
                        .flex_col()
                        .child(
                            title_page()
                                .clipped(format!("Set up {}", s.name)),
                        )
                        .child(
                            div()
                                .font_family(MONO)
                                .type_sm()
                                .text_color(theme::muted())
                                .clipped_path(shown),
                        ),
                ),
        )
        .when(!found.is_empty(), |d| d.child(div().type_lg().text_color(theme::body()).child(found)))
        .child(
            panel()
                .flex()
                .flex_col()
                .child(list_line(GIT, vec![git_row(shell, s, cx)]))
                .child(divider())
                .child(list_line(RUNTIME, vec![runtime_row(s, w, cx)]))
                .child(divider())
                .child(list_line(ACCOUNT, vec![account_row(s, w, cx)]))
                .child(divider())
                .child(list_line(
                    FILES,
                    std::iter::once(files_row(s, cx))
                        .chain(tools_row(s, cx))
                        // A plan that writes files offers AGENTS.md in its file list instead.
                        .chain(instructions_row(shell, s, cx).filter(|_| !reviewing && !s.plan.as_ref().is_some_and(|p| p.ready && s.writes(p))))
                        .chain(commit_row(s, cx))
                        .chain(fork_box_row(shell, s, w, cx))
                        .collect(),
                ))
                .child(divider())
                .child(list_line(SANDBOX, vec![sandbox_part(shell, s, w, cx)])),
        )
        .children(s.apply_error.clone().map(|(title, why)| notice(Tone::Fail, title, why)));
    // Its own child of the page, so the page can scroll to it.
    let files = review(shell, s, cx).map(|r| div().w_full().max_w(px(PAGE_WIDTH)).pt(px(theme::SPACE_16)).flex().flex_col().gap(px(theme::SPACE_16)).child(r));
    let scrolling = div()
        .id("setup-page")
        .size_full()
        .overflow_y_scroll()
        // Clear of the window's own buttons, which sit over the top left corner.
        .pt(px(56.))
        .pb(px(theme::SPACE_20))
        .px(px(theme::SPACE_28))
        .flex()
        .flex_col()
        .items_center()
        .child(body)
        .children(files)
        .scrolled(&shell.scroll("setup-page"));
    // The button that does the next thing stays in view however long the page is.
    div()
        .flex_1()
        .min_h_0()
        .flex()
        .flex_col()
        .when(s.reviewing && s.reveal_files.get(), |d| d.child(reveal_files_step(s, &shell.scroll("setup-page").handle)))
        .child(div().flex_1().min_h_0().child(scrolling))
        .child(
        div()
            .flex_none()
            .px(px(theme::SPACE_28))
            .py(px(theme::SPACE_16))
            .border_t_1()
            .border_color(theme::rule())
            .flex()
            .justify_center()
            .child(footer(s, w, cx).w_full().max_w(px(PAGE_WIDTH))),
    )
}

/// The New project form: a name, the folder it goes in, chosen in the system's folder picker,
/// and what the person wants to build. The full path shows before anything is made.
/// Why leaving the form waits while a copy runs: leaving would end it on one press.
const STOP_FIRST: &str = "A clone is running. Stop it first.";

fn new_project(shell: &Shell, form: &crate::onboard::NewProject, cx: &mut Context<Shell>) -> Div {
    use crate::onboard::Found;
    let target = form.target(cx);
    let label = |text: &'static str| {
        div().w(px(200.)).flex_none().pt(px(theme::SPACE_4)).type_base().font_weight(FontWeight::MEDIUM).text_color(theme::body()).child(text)
    };
    let row = |name: &'static str, field: AnyElement| div().flex().items_start().gap(px(theme::SPACE_12)).child(label(name)).child(div().flex_1().min_w_0().child(field));
    let place = div()
        .flex()
        .items_center()
        .gap(px(theme::SPACE_8))
        .child(match &form.parent {
            Some(parent) => div().flex_1().min_w_0().font_family(MONO).type_sm().text_color(theme::text()).clipped_path(parent.clone()),
            None => div().flex_1().min_w_0().type_base().text_color(theme::muted()).child("Not chosen yet"),
        })
        .child(
            button("new-project-choose", "Choose…", false)
                .tipped("Opens the folder picker. The project’s folder is made inside the folder you choose.")
                .on_click(cx.listener(|this, _, _, cx| this.new_project_choose(cx))),
        );
    let idea = div()
        .min_h(px(84.))
        .px(px(theme::SPACE_8))
        .py(px(theme::SPACE_6))
        .rounded(px(theme::RADIUS_8))
        .bg(theme::wash_hover())
        .border_1()
        .border_color(crate::input::frame(&form.idea, theme::ring()))
        .child(form.idea.clone());
    // The whole path, before anything is made, and what is there now.
    let creates = match &target {
        Ok((path, found)) if found.refusal().is_none() => {
            let says = match found {
                _ if form.url.is_some() => "Clones into",
                Found::Empty => "Uses the empty folder",
                _ => "Creates",
            };
            Some(
                div()
                    .flex()
                    .items_center()
                    .gap(px(theme::SPACE_6))
                    .type_base()
                    .text_color(theme::body())
                    .child(div().flex_none().child(says))
                    .child(div().min_w_0().font_family(MONO).type_sm().text_color(theme::text()).clipped_path(path.to_string_lossy().into_owned())),
            )
        }
        _ => None,
    };
    let found = target.as_ref().ok().map(|(_, found)| *found);
    let exists = (found == Some(Found::Holds)).then(|| {
        div()
            .flex()
            .flex_col()
            .gap(px(theme::SPACE_8))
            .child(notice(Tone::Warn, "This folder already exists", "It holds files, so co:op does not write into it. Open it as a project, or choose another name."))
            .child(
                div().flex().child(
                    button("new-project-open-existing", "Open it instead", false)
                        .on_click(cx.listener(|this, _, _, cx| this.new_project_open_existing(cx))),
                ),
            )
    });
    let other = (found == Some(Found::Other)).then(|| notice(Tone::Warn, "Something else has this name", "It is not a folder. Choose another name."));
    let failed = form.error.clone().map(|why| notice(Tone::Fail, "co:op could not create the folder", why));
    let clone = form.url.is_some();
    // A copy that runs: git's newest progress line, how long it has run, and Stop.
    let running = form.cloning.as_ref().map(|c| {
        let line = c.progress.lock().unwrap_or_else(|e| e.into_inner()).clone();
        let armed = shell.delete_waits(Shell::CLONE_STOP);
        div()
            .flex()
            .items_center()
            .gap(px(theme::SPACE_12))
            .child(crate::charts::working(Glyph::Fetch, theme::ICON_XS, theme::cyan()))
            .child(
                div()
                    .flex_1()
                    .min_w_0()
                    .flex()
                    .flex_col()
                    .child(div().type_base().text_color(theme::text()).child(format!("Cloning the repository{}", ran(Some(c.started)))))
                    .child(div().min_w_0().type_sm().text_color(theme::muted()).when(!line.is_empty(), |d| d.font_family(MONO)).clipped(if line.is_empty() { "Connecting…".to_string() } else { line })),
            )
            .child(
                if armed { danger_button("clone-stop", "Stop") } else { button("clone-stop", "Stop", false) }
                    .tipped(if armed { "Press again to end the clone now and remove the folder it started." } else { "Ends the clone. The first press asks, a second one stops it." })
                    .on_click(cx.listener(|this, _, _, cx| this.clone_stop(cx))),
            )
    });
    let address = form.url.as_ref().map(|u| u.read(cx).text().trim().to_string()).unwrap_or_default();
    let stopped = form.failure.clone().map(|f| {
        let web = f.access && address.to_ascii_lowercase().starts_with("https://");
        div()
            .flex()
            .flex_col()
            .gap(px(theme::SPACE_8))
            .child(notice(Tone::Fail, f.title, f.why))
            .child(
                div()
                    .flex()
                    .gap(px(theme::SPACE_8))
                    .child(button("clone-retry", "Try again", false).on_click(cx.listener(|this, _, _, cx| this.new_project_clone(cx))))
                    .when(web, |d| {
                        let open = address.clone();
                        d.child(
                            button("clone-open-address", "Open the address", false)
                                .tipped("Opens the repository’s page in the browser, where you can check the address and your access.")
                                .on_click(cx.listener(move |_, _, _, cx| cx.open_url(&open))),
                        )
                    }),
            )
    });
    // The address is checked as it is typed, so a refused one says why before Clone is pressed.
    let refused = crate::git::clone_url(&address).err().filter(|_| !address.is_empty()).map(|why| notice(Tone::Warn, "co:op does not clone from this address", why));
    let busy = form.cloning.is_some();
    let why = form.refusal(cx);
    let (verb, doing) = if clone {
        ("Clone", "Clones the repository into the new folder with Git, then opens its setup. No hook or submodule of the repository runs.")
    } else {
        ("Create", "Makes the folder, then opens its setup. co:op makes it a Git repository with the setup files.")
    };
    let create = match why {
        Some(why) => HERO.idle("new-project-create", verb, why).into_any_element(),
        None => HERO
            .button("new-project-create", verb, true)
            .tipped(doing)
            .on_click(cx.listener(move |this, _, _, cx| if clone { this.new_project_clone(cx) } else { this.new_project_create(cx) }))
            .into_any_element(),
    };
    let body = div()
        .w_full()
        .max_w(px(720.))
        .flex()
        .flex_col()
        .gap(px(theme::SPACE_16))
        .child(
            div()
                .flex()
                .items_center()
                .gap(px(theme::SPACE_8))
                .child(
                    crate::controls::icon_button_if("new-project-back", Glyph::Left, "Back. Nothing is made.", !busy, STOP_FIRST)
                        .on_click(cx.listener(move |this, _, _, cx| if !busy { this.new_project_close(cx) })),
                )
                .child(
                    title_page()
                        .child(if clone { "Clone from a URL" } else { "New project" }),
                ),
        )
        .child(
            panel()
                .px(px(theme::SPACE_20))
                .py(px(theme::SPACE_16))
                .flex()
                .flex_col()
                .gap(px(theme::SPACE_16))
                .children(form.url.as_ref().map(|url| row("Address", div().flex().flex_col().gap(px(theme::SPACE_8)).child(crate::controls::text_field(url)).children(refused).into_any_element())))
                .child(row(
                    "Name",
                    div()
                        .flex()
                        .flex_col()
                        .gap(px(theme::SPACE_4))
                        .child(crate::controls::text_field(&form.name).when(form.name_error(cx).is_some(), |d| d.border_color(theme::danger())))
                        .children(form.name_error(cx).map(|why| div().type_sm().text_color(theme::danger()).child(why)))
                        .into_any_element(),
                ))
                .child(row("Where", place.into_any_element()))
                .when(!clone, |d| d.child(row("What do you want to build?", idea.into_any_element())))
                .children(creates)
                .children(running),
        )
        .children(exists)
        .children(other)
        .children(failed)
        .children(stopped);
    div()
        .flex_1()
        .min_h_0()
        .flex()
        .flex_col()
        .child(
            div()
                .id("new-project-page")
                .flex_1()
                .min_h_0()
                .overflow_y_scroll()
                .pt(px(56.))
                .pb(px(theme::SPACE_20))
                .px(px(theme::SPACE_28))
                .flex()
                .flex_col()
                .items_center()
                .child(body)
                .scrolled(&shell.scroll("new-project-page")),
        )
        .child(
            div()
                .flex_none()
                .px(px(theme::SPACE_28))
                .py(px(theme::SPACE_16))
                .border_t_1()
                .border_color(theme::rule())
                .flex()
                .justify_center()
                .child(
                    div()
                        .w_full()
                        .max_w(px(720.))
                        .flex()
                        .items_center()
                        .justify_end()
                        .gap(px(theme::SPACE_8))
                        .child(if busy {
                            HERO.idle("new-project-cancel", "Cancel", STOP_FIRST).into_any_element()
                        } else {
                            HERO.button("new-project-cancel", "Cancel", false).on_click(cx.listener(|this, _, _, cx| this.new_project_close(cx))).into_any_element()
                        })
                        .child(create),
                ),
        )
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::setup::{Check, Choices, Plan};

    /// A line with a problem in any part shows the problem; one with nothing open is done.
    #[test]
    fn a_line_shows_its_most_urgent_part() {
        let most = |marks: &[Mark]| most_urgent(marks.iter().copied());
        assert!(most(&[Mark::Done, Mark::Problem, Mark::Busy]) == Mark::Problem);
        // A failure outranks a line that only waits for a press, so it is not hidden behind one.
        assert!(most(&[Mark::Problem, Mark::Failed, Mark::Todo]) == Mark::Failed);
        assert!(most(&[Mark::Done, Mark::Todo]) == Mark::Todo);
        assert!(most(&[Mark::Todo, Mark::Busy]) == Mark::Busy);
        assert!(most(&[Mark::Done]) == Mark::Done);
    }

    /// Project files says set up only when nothing waits to be committed, and a failed commit
    /// keeps coop's reason as it came, with where to look when Git could not sign it.
    #[test]
    fn project_files_agree_with_their_commit() {
        assert_eq!(set_up_words(0, false, None), (true, "co:op is set up in this project.".to_string()));
        assert_eq!(set_up_words(1, false, None), (false, "co:op’s files are written; 1 is not committed yet.".to_string()));
        assert_eq!(set_up_words(5, false, None), (false, "co:op’s files are written; 5 are not committed yet.".to_string()));
        // A last commit that could not be read is no proof the files are in it.
        assert_eq!(set_up_words(0, true, None), (false, "co:op’s files are written; the last commit could not be checked.".to_string()));
        // A file a fork's box copies and the last commit lacks: not set up, and named.
        let waits = Some(".tool-versions");
        assert_eq!(set_up_words(0, false, waits), (false, "co:op’s files are written; .tool-versions is not committed yet.".to_string()));
        assert_eq!(set_up_words(2, false, waits).1, "co:op’s files are written; 2 are not committed yet.");
        let failed = commit_failure("error: gpg failed to sign the data");
        assert!(failed.starts_with("error: gpg failed to sign the data\n"));
        assert!(failed.contains("Git signing key"));
        assert!(!failed.contains("git "), "no command as the way forward");
        let changed = crate::onboard::SETUP_FILES_CHANGED;
        assert_eq!(commit_failure(changed), changed, "files that changed are no signing problem");
    }

    /// A failed commit and a last commit that could not be read each get the shared notice's
    /// title, with the reason as it came; with no error there is no problem to show.
    #[test]
    fn a_setup_commit_problem_names_what_failed() {
        let mut s = Setup::new(Plan::default(), Choices::default(), 1);
        assert_eq!(commit_problem(&s), None);
        let why = "fatal: unable to read tree 4b825dc";
        s.commit_error = Some(why.into());
        assert_eq!(commit_problem(&s), Some(("co:op could not check the setup commit", why.to_string())));
        s.plan.as_mut().expect("a plan").uncommitted = vec!["AGENTS.md".into()];
        let (title, detail) = commit_problem(&s).expect("a problem");
        assert_eq!(title, "co:op could not commit the setup files");
        assert_eq!(detail, commit_failure(why));
    }

    /// A failed check of this Mac names itself in the notice's title only: the line above it
    /// says what happens next, so the two never say the same thing.
    #[test]
    fn a_failed_check_of_this_mac_is_said_once() {
        let (title, line) = RUNTIME_UNCHECKED;
        assert_eq!(title, "co:op could not check this Mac");
        assert!(!line.contains(title) && !line.contains("could not"), "the line does not repeat the notice: {line}");
    }

    /// The file a fork's box waits for comes from co:op's own notice, and only once the project is set up.
    #[test]
    fn a_fork_box_names_the_file_it_waits_for() {
        let mut plan = Plan { ready: true, initialized: true, ..Plan::default() };
        assert_eq!(fork_box_waits(&plan), None);
        let why = "The box Dockerfile copies .tool-versions, and a fork starts from the last commit.";
        plan.notices.push(("A fork's box cannot be built until .tool-versions is committed".into(), why.into()));
        assert_eq!(fork_box_waits(&plan).as_deref(), Some(".tool-versions"));
        plan.notices[0].0 = "A fork's box cannot be built yet".into();
        assert_eq!(fork_box_waits(&plan).as_deref(), Some("a file a fork’s box needs"));
        plan.initialized = false;
        assert_eq!(fork_box_waits(&plan), None, "not set up: the line says what is left to write");
    }

    /// The page moves to the file list on the first frame that lays it out, however many frames
    /// that takes (the old five tries 50 ms apart gave up before a late layout), and only once:
    /// a person who scrolls away is not pulled back.
    #[test]
    fn the_file_list_comes_into_view_when_it_is_laid_out() {
        let pending = std::cell::Cell::new(true);
        let late = 8;
        for _ in 0..late {
            assert_eq!(files_reveal(&pending, None, 900.), None);
            assert!(pending.get(), "a frame without the list leaves the move waiting");
        }
        assert!(late > 5, "later than the old five tries");
        assert_eq!(files_reveal(&pending, Some(640.), 900.), Some(-640.));
        assert!(!pending.get());
        assert_eq!(files_reveal(&pending, Some(640.), 900.), None, "moved once");
        // As far as the page scrolls, and never down.
        pending.set(true);
        assert_eq!(files_reveal(&pending, Some(640.), 300.), Some(-300.));
        pending.set(true);
        assert_eq!(files_reveal(&pending, Some(-20.), 300.), Some(0.));
        // Closing the list clears the flag: nothing moves.
        pending.set(false);
        assert_eq!(files_reveal(&pending, Some(640.), 900.), None);
    }

    /// Each failure's line names the state and its notice names what failed, so the two never say
    /// the same thing; the reason itself goes into the notice as it came.
    #[test]
    fn a_failure_line_does_not_repeat_its_notice() {
        let pairs = [READ_FAILED, TOOLS_UNCHECKED, RUNTIME_UNCHECKED];
        for (title, line) in pairs {
            assert!(!line.contains(title) && !line.contains("could not"), "{line} repeats {title}");
        }
        assert_eq!(READ_FAILED.0, "co:op could not read this project");
        assert_eq!(TOOLS_UNCHECKED.0, "co:op could not check the project’s tools");
        assert_eq!(TOOL_VERSIONS_UNSAVED, "co:op could not save the tool versions");
        assert_eq!(fix_stopped("Cargo"), "Adding Cargo stopped.");
    }

    /// The press that builds the sandbox has one label, on its line and in the footer.
    #[test]
    fn the_sandbox_build_has_one_label_for_each_state() {
        let mut s = Setup::new(Plan::default(), Choices::default(), 1);
        assert_eq!(prepare_label(&s), "Prepare the sandbox");
        s.prepare_failed = true;
        assert_eq!(prepare_label(&s), "Try again");
        s.prepare_stopped = true;
        assert_eq!(prepare_label(&s), "Start again");
        s.check = Some(Check { prepare: ["coop", "build", "--egress", "filtered"].map(String::from).to_vec(), ..Check::default() });
        assert_eq!(prepare_label(&s), "Approve and build");
    }
}
