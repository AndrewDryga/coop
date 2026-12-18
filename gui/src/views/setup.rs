//! The welcome page of a first launch, and the page that sets one project up.
use gpui::{AnyElement, Context, Div, FontWeight, IntoElement, SharedString, div, img, prelude::*, px, uniform_list};

use crate::controls::{ButtonSize, action, button, icon_button, idle_button, toggle_chip};
use crate::model::*;
use crate::onboard::{FixStage, Setup, Step, ToolFix};
use crate::setup::{self, Runtime};
use crate::theme::{self, DISPLAY, MONO, alpha};
use crate::ui::*;

pub fn render(shell: &Shell, w: &World, cx: &mut Context<Shell>) -> Div {
    match &shell.setup {
        Some(s) => page(shell, s, w, cx),
        None => welcome(shell, w, cx),
    }
}

/// The size the two pages use for the button that does what a person came to do, and its
/// waiting form. The only button bigger than Large.
const HERO: ButtonSize = ButtonSize { height: 38., pad: theme::SPACE_20, text: theme::TEXT_LG, radius: theme::RADIUS_10 };

fn welcome(shell: &Shell, w: &World, cx: &mut Context<Shell>) -> Div {
    div()
        .flex_1()
        .min_h_0()
        .flex()
        .flex_col()
        .items_center()
        .justify_center()
        .gap(px(14.))
        .px(px(40.))
        // A folder dropped anywhere on the page opens it.
        .on_drop(cx.listener(|this, dropped: &gpui::ExternalPaths, _, cx| this.add_projects(dropped.paths().to_vec(), cx)))
        .child(img("coop-lockup.svg").w(px(176.)).h(px(48.)))
        .child(
            div()
                .mt(px(14.))
                .max_w(px(560.))
                .text_align(gpui::TextAlign::Center)
                .font_family(DISPLAY)
                .text_size(px(26.))
                .line_height(px(34.))
                .font_weight(FontWeight::SEMIBOLD)
                .text_color(theme::text())
                .child("Run coding agents in parallel, each in its own sandbox."),
        )
        .child(
            div()
                .max_w(px(520.))
                .text_align(gpui::TextAlign::Center)
                .text_size(px(14.))
                .line_height(px(21.))
                .text_color(theme::body())
                .child("Open a project folder to begin. You see every file Coop adds before it is written."),
        )
        .child(
            div()
                .mt(px(12.))
                .flex()
                .items_center()
                .gap(px(10.))
                .child(
                    HERO.button("welcome-open", "Open a project", true)
                        .gap(px(10.))
                        .child(div().text_size(px(12.)).font_weight(FontWeight::MEDIUM).opacity(0.7).child("⌘O"))
                        .on_click(cx.listener(|this, _, _, cx| this.choose_project(cx))),
                )
                .child(
                    HERO.button("welcome-demo", "Try a demo project", false)
                        .tooltip(tip("Opens a sample project with simulated agents. Nothing is installed, and no account is used."))
                        .on_click(cx.listener(|this, _, window, cx| this.enter_demo(window, cx))),
                ),
        )
        .child(div().text_size(px(12.5)).text_color(theme::muted()).child(match &shell.opening {
            Some(name) => format!("Reading {name}…"),
            None => "You can also drop a folder on this window.".to_string(),
        }))
        .children(
            (!w.notes.is_empty())
                .then(|| div().mt(px(10.)).w_full().max_w(px(560.)).child(notice(Tone::Fail, "Coop could not start", w.notes.join(" ")))),
        )
}

#[derive(Clone, Copy, PartialEq)]
enum Mark {
    Done,
    Todo,
    Busy,
    Problem,
}

fn mark(m: Mark) -> AnyElement {
    match m {
        Mark::Done => icon("check-circle", 18., theme::success()).into_any_element(),
        Mark::Todo => icon("ring", 18., theme::white(0.32)).into_any_element(),
        Mark::Problem => icon("alert", 18., theme::warning()).into_any_element(),
        // A ring that breathes: the app's clock draws it, as it draws every pulse.
        Mark::Busy => {
            let phase = if crate::charts::still() { 0.64 } else { ((now() * 2.4).sin() as f32 + 1.0) / 2.0 };
            icon("ring", 18., alpha(theme::cyan(), 0.45 + 0.55 * phase)).into_any_element()
        }
    }
}

/// One line of the list: where it stands, what it is, one sentence, and what to press.
fn row(m: Mark, title: impl Into<SharedString>, detail: impl Into<SharedString>, actions: Vec<AnyElement>) -> Div {
    row_with(m, title, detail, None, actions)
}

/// A bar that fills as a build goes through its steps. Before Docker names the first step it
/// shows a short piece, so the line reads as started.
fn progress_bar(step: Option<(u32, u32)>) -> AnyElement {
    let done = step.map_or(0.03, |(n, of)| (n as f32 / of as f32).clamp(0.03, 1.0));
    div()
        .mt(px(7.))
        .h(px(4.))
        .w_full()
        .rounded(px(2.))
        .bg(theme::white(0.08))
        .child(div().h_full().w(gpui::relative(done)).rounded(px(2.)).bg(theme::cyan()))
        .into_any_element()
}

/// How long a build has run, after its step: " · 42 s", " · 3 min". Empty before it started.
fn ran(at: Option<std::time::Instant>) -> String {
    match at.map(|at| at.elapsed().as_secs()) {
        None => String::new(),
        Some(s) if s < 60 => format!(" · {s} s"),
        Some(s) => format!(" · {} min", s / 60),
    }
}

/// Stop on a long build's line. Stopping interrupts running work, so the first press arms it
/// and a second within 6 s stops it. `n` keeps the ids of the lines apart.
fn stop_build(n: usize, image: bool, shell: &Shell, cx: &mut Context<Shell>) -> AnyElement {
    let armed = shell.delete_waits(&Shell::setup_stop_key(image));
    button(("setup-stop-build", n), if armed { "Press again to stop" } else { "Stop the build" }, false)
        .tooltip(tip(if armed {
            "Ends the build now. Steps it finished are kept for the next build."
        } else {
            "Ends the build. The first press asks, a second one stops it."
        }))
        .on_click(cx.listener(move |this, _, _, cx| this.setup_stop_build(image, cx)))
        .into_any_element()
}

/// A line of the list with something under its sentence, such as a progress bar.
fn row_with(
    m: Mark,
    title: impl Into<SharedString>,
    detail: impl Into<SharedString>,
    under: Option<AnyElement>,
    actions: Vec<AnyElement>,
) -> Div {
    let detail: SharedString = detail.into();
    div()
        .min_h(px(58.))
        .px(px(18.))
        .py(px(11.))
        .flex()
        .items_center()
        .gap(px(14.))
        .child(div().flex_none().child(mark(m)))
        .child(
            div()
                .flex_1()
                .min_w_0()
                .flex()
                .flex_col()
                .gap(px(1.))
                .child(div().text_size(px(13.5)).font_weight(FontWeight::MEDIUM).text_color(theme::text()).child(title.into()))
                .when(!detail.is_empty(), |d| {
                    d.child(
                        div()
                            .text_size(px(12.5))
                            .line_height(px(18.))
                            .text_color(if m == Mark::Problem { theme::body() } else { theme::muted() })
                            .child(detail),
                    )
                })
                .children(under),
        )
        .child(div().flex_none().flex().items_center().gap(px(8.)).children(actions))
}

fn divider() -> Div {
    div().h(px(1.)).mx(px(18.)).bg(theme::rule())
}

fn git_row(s: &Setup, cx: &mut Context<Shell>) -> Div {
    let (Some(plan), check) = (&s.plan, &s.check) else { return row(Mark::Busy, "Git repository", "Reading the folder…", Vec::new()) };
    if check.as_ref().is_some_and(|c| !c.git_installed) {
        return row(
            Mark::Problem,
            "Git is not installed",
            "macOS installs Git with Apple's developer tools. This page continues by itself when it is there.",
            vec![
                button("setup-git-install", "Install Git", false)
                    .on_click(cx.listener(|this, _, _, cx| this.setup_install_git(cx)))
                    .into_any_element(),
            ],
        );
    }
    // A fork's .git/config is its agent's, and a fetch there would run what it names.
    if let Some((name, checkout)) = plan.fork.clone() {
        let says = format!("This folder is fork {name} of {checkout}. Setup and Git fetches belong in the checkout.");
        return row(
            Mark::Problem,
            "This folder is a fork",
            says,
            vec![
                button("setup-open-checkout", "Open the checkout", false)
                    .tooltip(tip("Opens the checkout's setup page. Nothing runs in this folder."))
                    .on_click(cx.listener(move |this, _, _, cx| this.open_folders(vec![checkout.clone()], cx)))
                    .into_any_element(),
            ],
        );
    }
    if plan.offers_fetch() {
        return row(
            Mark::Problem,
            "The Git history is incomplete",
            "This checkout is a shallow clone. Coop reads the whole history to check an agent's work, so no task can run here yet. \
             Setup and writing tasks work.",
            vec![
                button("setup-git-fetch", "Fetch the full history", false)
                    .tooltip(tip("Runs git fetch --unshallow in this folder and shows its output. Nothing else is changed."))
                    .on_click(cx.listener(|this, _, _, cx| this.setup_fetch_history(cx)))
                    .into_any_element(),
                button("setup-git-recheck", "Check again", false)
                    .tooltip(tip("Reads the folder again, after a fetch here or in a terminal."))
                    .on_click(cx.listener(|this, _, _, cx| this.setup_replan(cx)))
                    .into_any_element(),
            ],
        );
    }
    if plan.git_repository {
        return row(Mark::Done, "Git repository", "", Vec::new());
    }
    if s.choices.git_init {
        return row(Mark::Todo, "Git repository", "A repository is created in this folder together with the project files.", Vec::new());
    }
    row(
        Mark::Todo,
        "This folder is not a Git repository",
        "Coop keeps each agent's work on a Git branch, so the project has to be a repository.",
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

fn get_apple(cx: &mut Context<Shell>) -> AnyElement {
    get_runtime("setup-get-apple", "Get Apple Container", "https://github.com/apple/container/releases", cx)
}

/// One button per runtime Coop works with, each opening its download page.
fn get_runtimes(cx: &mut Context<Shell>) -> Vec<AnyElement> {
    vec![
        get_apple(cx),
        get_runtime("setup-get-orbstack", "Get OrbStack", "https://orbstack.dev/download", cx),
        get_runtime("setup-get-docker", "Get Docker Desktop", "https://www.docker.com/products/docker-desktop/", cx),
    ]
}

fn start_apple(cx: &mut Context<Shell>) -> AnyElement {
    button("setup-apple-start", "Start Apple Container", false)
        .on_click(cx.listener(|this, _, _, cx| this.setup_start_apple(cx)))
        .into_any_element()
}

fn runtime_row(s: &Setup, w: &World, cx: &mut Context<Shell>) -> Div {
    let Some(check) = &s.check else {
        return match &s.check_error {
            // The page asks again every few seconds, so this line clears itself.
            Some(why) => row(
                Mark::Problem,
                "Coop could not check this Mac",
                why.clone(),
                vec![
                    button("setup-runtime-recheck", "Check again", false)
                        .tooltip(tip("Asks Coop about Git and the container runtime again."))
                        .on_click(cx.listener(|this, _, _, cx| this.setup_recheck(cx)))
                        .into_any_element(),
                ],
            ),
            None => row(Mark::Busy, "Container runtime", "Looking for one…", Vec::new()),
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
            row(Mark::Done, "Container runtime", format!("{name} is running."), Vec::new())
        }
        Runtime::Stopped if check.runtime_name == "container" => {
            row(Mark::Problem, "Apple Container is stopped", "This page continues when Apple Container starts.", vec![start_apple(cx)])
        }
        Runtime::Stopped => match app {
            Some((name, _)) => row(
                Mark::Problem,
                format!("{name} is not running"),
                "Agents run in containers. This page continues by itself once it is up.",
                vec![
                    button("setup-runtime-start", "Start it", false)
                        .on_click(cx.listener(|this, _, _, cx| this.setup_start_runtime(cx)))
                        .into_any_element(),
                ],
            ),
            // No app to open: Docker runs some other way here, or not at all.
            None => row(
                Mark::Problem,
                "Docker is not running",
                "Start Docker, or get an app that runs it. This page continues by itself once it is up.",
                get_runtimes(cx),
            ),
        },
        Runtime::Missing if check.runtime_name == "container" => row(
            Mark::Problem,
            "Apple Container needs an update",
            "Coop needs Apple Container 1.7.1 or later in the 1.x series. Start it once the update is installed.",
            vec![get_apple(cx), start_apple(cx)],
        ),
        Runtime::Missing if w.runtime_issue == Some(RuntimeIssue::MissingContainer) => row(
            Mark::Problem,
            "Apple Container was not found",
            "Install Apple Container to continue with your selected runtime.",
            vec![get_apple(cx)],
        ),
        Runtime::Missing => row(
            Mark::Todo,
            "A container runtime is needed",
            "Install Apple Container on macOS 26 or later, or open OrbStack or Docker Desktop. This page continues by itself.",
            get_runtimes(cx),
        ),
    }
}

/// Every agent has its button on this line at every moment, so a wrong press is one more press to
/// undo: the agent whose sign-in is running shows its panel again, and another one stops that
/// sign-in and starts its own.
fn account_row(s: &Setup, w: &World, cx: &mut Context<Shell>) -> Div {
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
            let frame = action_if(("setup-connect", i), !done && !waits)
                .h(px(28.))
                .px(px(10.))
                .flex()
                .flex_none()
                .items_center()
                .gap(px(6.))
                .rounded(px(8.))
                .border_1()
                .text_size(px(12.5))
                .font_weight(FontWeight::SEMIBOLD)
                .tooltip_show_delay(std::time::Duration::from_millis(120));
            if done {
                return frame
                    .border_color(theme::white(0.08))
                    .text_color(theme::body())
                    .tooltip(tip(format!("{name} is signed in.")))
                    .child(icon("check-circle", 13., theme::success()))
                    .child(name)
                    .into_any_element();
            }
            if waits {
                return frame
                    .border_color(theme::white(0.08))
                    .text_color(theme::white(0.36))
                    .tooltip(tip("The sign-in runs in the sandbox, which is being built."))
                    .child(agent_icon(&agent, RunKind::Run, 13., theme::white(0.36)))
                    .child(name)
                    .into_any_element();
            }
            let why = match &running {
                Some(_) if on => "Shows this sign-in again.".to_string(),
                Some(other) => format!("Stops the sign-in to {} and starts this one.", setup::agent_name(other)),
                None => format!("Signs in to {name} in a panel below."),
            };
            frame
                .bg(if on { alpha(theme::cyan(), 0.14) } else { theme::white(0.06) })
                .border_color(if on { alpha(theme::cyan(), 0.55) } else { theme::white(0.10) })
                .text_color(theme::text())
                .hover(|s| s.bg(theme::white(0.10)))
                .tooltip(tip(why))
                .child(agent_icon(&agent, RunKind::Run, 13., if on { theme::cyan() } else { theme::text() }))
                .child(name)
                .on_click(cx.listener(move |this, _, _, cx| this.setup_connect(&agent, cx)))
                .into_any_element()
        })
        .collect();
    if let Some(agent) = &running {
        let detail = "Follow the steps in the panel below. Pressing another account stops this sign-in and starts that one.";
        return row(Mark::Busy, format!("Signing in to {}", setup::agent_name(agent)), detail, buttons);
    }
    if !signed_in.is_empty() {
        let names: Vec<String> = signed_in.iter().map(|a| setup::agent_name(a)).collect();
        let detail = format!("{} {} signed in.", setup::list(&names), if names.len() == 1 { "is" } else { "are" });
        return row(Mark::Done, "AI account", detail, buttons);
    }
    if waits {
        return row(Mark::Todo, "Sign in to an AI account", "Ready once the sandbox is built: the sign-in runs in it.", buttons);
    }
    row(Mark::Todo, "Sign in to an AI account", "Use a subscription you already have. Coop keeps the sign-in on this Mac.", buttons)
}

fn files_row(s: &Setup, cx: &mut Context<Shell>) -> Div {
    if let Some(why) = &s.plan_error {
        return row(
            Mark::Problem,
            "Coop could not read this project",
            why.clone(),
            vec![
                button("setup-replan", "Try again", false).on_click(cx.listener(|this, _, _, cx| this.setup_replan(cx))).into_any_element(),
            ],
        );
    }
    let Some(plan) = &s.plan else { return row(Mark::Busy, "Project files", "Reading the project…", Vec::new()) };
    if plan.done() {
        return row(Mark::Done, "Project files", "Coop is set up in this project.", Vec::new());
    }
    if s.applying {
        return row(Mark::Busy, "Project files", "Writing the files…", Vec::new());
    }
    if !plan.ready {
        return row(Mark::Todo, "Project files", "Shown once the folder is a Git repository.", Vec::new());
    }
    let (new, changed) = (plan.files().filter(|c| !c.changes).count(), plan.files().filter(|c| c.changes).count());
    let look = || {
        button("setup-review", if s.reviewing { "Hide the files" } else { "Look at the files" }, false)
            .on_click(cx.listener(|this, _, _, cx| this.setup_review(cx)))
            .into_any_element()
    };
    // A project Coop set up before is done here, unless the person accepted a change to it.
    if !s.writes(plan) {
        return row(Mark::Done, "Project files", "Coop is set up in this project.", Vec::new());
    }
    let count = |n: usize, word: &str| format!("{n} file{} {word}", if n == 1 { "" } else { "s" });
    let detail = match (new, changed) {
        (n, 0) => format!("{} to add. Your own files stay as they are.", count(n, "")).replace("  ", " "),
        (0, c) => format!("{} to change.", count(c, "")).replace("  ", " "),
        (n, c) => format!("{} to add and {c} to change. Your other files stay as they are.", count(n, "")).replace("  ", " "),
    };
    row(
        if s.planning { Mark::Busy } else { Mark::Todo },
        "Project files",
        detail,
        vec![look()],
    )
}

/// The languages the agents' box cannot build yet, with coop's offer to add them. `None` when
/// the box has what the project needs.
fn tools_row(s: &Setup, cx: &mut Context<Shell>) -> Option<Div> {
    if s.choices.pin_tools {
        let detail = "Added to .tool-versions together with the project files. Preparing the sandbox then builds the box with it.";
        return Some(row(Mark::Todo, "Languages for the agents' box", detail, Vec::new()));
    }
    let plan = s.plan.as_ref()?;
    let Some((title, detail)) = plan.tools_question.clone() else {
        // Coop will not guess a version the project does not name, so it says what to write.
        let (title, detail) = plan.notices.iter().find(|(title, _)| title.starts_with("Agents cannot build"))?.clone();
        let again = button("setup-tools-replan", "Check again", false)
            .tooltip(tip("Reads the project again, after .tool-versions names the version."))
            .on_click(cx.listener(|this, _, _, cx| this.setup_replan(cx)));
        return Some(row(Mark::Problem, title, detail, vec![again.into_any_element()]));
    };
    let add = button("setup-pin-tools", "Add to the box", false).on_click(cx.listener(|this, _, _, cx| this.setup_pin_tools(cx)));
    Some(row(Mark::Todo, title, detail, vec![add.into_any_element()]))
}

/// Coop's offer to add its instructions to an AGENTS.md the project already had. Preview changes
/// shows the change below the line and chooses nothing; only its Accept adds the change to the
/// files to write. `None` when the file is coop's own or already has the section.
fn instructions_row(shell: &Shell, s: &Setup, cx: &mut Context<Shell>) -> Option<Div> {
    let offer = s.plan.as_ref()?.instructions.as_ref()?;
    let lacks = "Add Coop’s task queue and commit rules after your own instructions.";
    let note = |detail: String| match &s.instructions_note {
        Some(why) => (Mark::Problem, format!("{why}\n{detail}")),
        None => (Mark::Todo, detail),
    };
    if s.choices.add_instructions || offer.selected {
        let (title, detail) = match offer.update {
            true => ("Update AGENTS.md", "Only Coop’s marked section will change."),
            false => ("Include AGENTS.md", "Coop’s instructions will follow yours."),
        };
        let undo = button("setup-keep-instructions", "Keep original", false)
            .tooltip(tip("Takes the change out of the files to write."))
            .on_click(cx.listener(|this, _, _, cx| this.setup_leave_instructions(cx)));
        return Some(row(Mark::Done, title, detail, vec![undo.into_any_element()]));
    }
    if !offer.available {
        let detail = format!("{lacks} {}", offer.reason);
        let copy = button("setup-copy-instructions", "Copy the section", false)
            .tooltip(tip("Copies Coop's instructions, to paste into AGENTS.md yourself."))
            .on_click(cx.listener(|this, _, _, cx| this.copy_setup_instructions(cx)));
        return Some(row(Mark::Problem, "Your AGENTS.md lacks Coop's instructions", detail, vec![copy.into_any_element()]));
    }
    // The preview has its own Accept and Cancel.
    let actions = match s.instructions_preview {
        Some(_) => Vec::new(),
        None => vec![
            button("setup-add-instructions", "Preview changes", false)
                .tooltip(tip("Shows the change to AGENTS.md. Nothing is added to the files to write until you accept it."))
                .on_click(cx.listener(|this, _, _, cx| this.setup_preview_instructions(cx)))
                .into_any_element(),
        ],
    };
    let (title, detail) = match offer.update {
        true => ("Update AGENTS.md", "Preview the latest version of Coop’s section. Your own instructions stay as they are.".to_string()),
        false => ("Add Coop instructions to AGENTS.md", lacks.to_string()),
    };
    let (mark, detail) = note(detail);
    let line = row(mark, title, detail, actions);
    Some(match &s.instructions_preview {
        Some(preview) => div().flex().flex_col().child(line).child(instructions_preview(shell, preview, cx)),
        None => line,
    })
}

/// The change to AGENTS.md as it would be written, with the presses that accept it or close it.
fn instructions_preview(shell: &Shell, p: &crate::onboard::Proposal, cx: &mut Context<Shell>) -> Div {
    let change = p.change();
    let body: AnyElement = match (&p.plan, &p.error, change) {
        (_, Some(why), _) => notice(Tone::Fail, "Coop could not show the change", why.clone()).into_any_element(),
        (None, None, _) => div().text_size(px(12.5)).text_color(theme::muted()).child("Reading the change…").into_any_element(),
        (Some(_), None, None) if p.incomplete() => notice(
            Tone::Warn,
            "The full change is too large to preview",
            "AGENTS.md will stay unchanged. Copy the section and review it in your editor. Replace the existing marked section if there is one.",
        )
        .into_any_element(),
        (Some(_), None, None) => notice(Tone::Warn, "Coop has no change for AGENTS.md now", "The file changed since the page read it.")
            .into_any_element(),
        (Some(_), None, Some(_)) => diff_panel(shell, "setup-instructions-content", p.rows.clone(), &p.scroll, cx),
    };
    let accept = match change {
        None if p.incomplete() => button("setup-copy-instructions", "Copy the section", false)
            .on_click(cx.listener(|this, _, _, cx| this.copy_setup_instructions(cx)))
            .into_any_element(),
        Some(_) => button("setup-accept-instructions", "Accept the change", true)
            .tooltip(tip("Includes this change in the setup review. Nothing is written yet."))
            .on_click(cx.listener(|this, _, _, cx| this.setup_accept_instructions(cx)))
            .into_any_element(),
        None => idle_button("setup-accept-instructions", "Accept the change", "There is no change on screen to accept.").into_any_element(),
    };
    let cancel = button("setup-cancel-instructions", "Cancel", false)
        .tooltip(tip("Closes the preview. AGENTS.md stays out of the files to write."))
        .on_click(cx.listener(|this, _, _, cx| this.setup_close_instructions(cx)));
    div()
        .px(px(18.))
        .pb(px(14.))
        .pl(px(50.))
        .flex()
        .flex_col()
        .gap(px(10.))
        .child(div().text_size(px(12.5)).text_color(theme::muted()).child("AGENTS.md as Coop would change it"))
        .child(body)
        .child(div().flex().justify_end().gap(px(8.)).child(cancel).child(accept))
}

/// Why a press that writes, commits or builds waits in a fork's folder: its setup is the checkout's.
const IN_FORK: &str = "This folder is a fork; set up the checkout.";

fn in_fork(s: &Setup) -> bool {
    s.plan.as_ref().is_some_and(|p| p.fork.is_some())
}

/// The setup files the last commit lacks, with the press that commits them and nothing else.
/// `None` when the last commit holds them all, and before the files are written.
fn commit_row(s: &Setup, cx: &mut Context<Shell>) -> Option<Div> {
    let plan = s.plan.as_ref().filter(|p| p.set_up())?;
    if plan.uncommitted.is_empty() {
        return s.commit_error.as_ref().map(|why| {
            let again = button("setup-commit-replan", "Check again", false)
                .tooltip(tip("Reads the project and its last commit again."))
                .on_click(cx.listener(|this, _, _, cx| this.setup_replan(cx)));
            row(Mark::Problem, "Check the setup commit", why.clone(), vec![again.into_any_element()])
        });
    }
    let n = plan.uncommitted.len();
    let title = if n == 1 { "1 setup file is not committed".to_string() } else { format!("{n} setup files are not committed") };
    if s.committing {
        return Some(row(Mark::Busy, title, "Committing them…", Vec::new()));
    }
    let shown = 6;
    let mut lines = vec!["A fork starts from the last commit, so a task that runs in a fork does not have them.".to_string()];
    lines.extend(plan.uncommitted.iter().take(shown).cloned());
    if n > shown {
        lines.push(format!("and {} more", n - shown));
    }
    lines.extend(s.commit_error.clone());
    let commit = match in_fork(s) {
        true => idle_button("setup-commit-files", "Commit the setup files", IN_FORK).into_any_element(),
        false => button("setup-commit-files", "Commit the setup files", false)
            .tooltip(tip("One commit named “Set up Coop” with only these files. No commit hook runs. Your other changes stay as they are."))
            .on_click(cx.listener(|this, _, _, cx| this.setup_commit_files(cx)))
            .into_any_element(),
    };
    let mark = if s.commit_error.is_some() { Mark::Problem } else { Mark::Todo };
    Some(row(mark, title, lines.join("\n"), vec![commit]))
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
                    _ if stopped => Some("Needs the container runtime to be running."),
                    _ if s.prepare.is_some() || s.base.is_some() => Some("Waits for the sandbox build that is running."),
                    _ => None,
                };
                Some(match why {
                    Some(why) => idle_button(("setup-next-build", which), "Build the sandbox again", why).into_any_element(),
                    None => button(("setup-next-build", which), "Build the sandbox again", false)
                        .tooltip(tip("Builds the project's sandbox with its current files, then checks the tools in it."))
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
                            .tooltip(tip(format!("Runs  {line}  in a tab below, in this project's folder.")))
                            .on_click(cx.listener(move |this, _, _, cx| this.setup_run_fix(steps.clone(), cx)))
                            .into_any_element()
                    }
                })
            }
        })
        .collect()
}

/// A file the box Dockerfile copies that the last commit lacks and setup did not write, in coop's
/// own words. Where coop can commit that file alone, the press shows it first and its preview
/// commits it; otherwise the words keep the command that commits it.
fn fork_box_row(shell: &Shell, s: &Setup, w: &World, cx: &mut Context<Shell>) -> Option<Div> {
    let plan = s.plan.as_ref().filter(|p| p.set_up())?;
    let (title, detail) = plan.notices.iter().find(|(title, _)| title.starts_with("A fork's box cannot be built"))?.clone();
    let offered = plan.uncommitted_tool_versions.is_some();
    // The command coop names is a button: the page's own commit, or Run the fix.
    let (said, command) = detail.split_once(" Commit it: ").unwrap_or((detail.as_str(), ""));
    let mut detail = said.to_string();
    let next = if offered || command.is_empty() { Vec::new() } else { setup::next_actions(&[command.to_string()]) };
    if let Some(why) = &s.tool_versions_error {
        detail = format!("{detail}\n{why}");
    }
    let actions = match (offered, &s.tool_versions_preview) {
        (true, None) if in_fork(s) => vec![idle_button("setup-commit-tool-versions", "Commit .tool-versions", IN_FORK).into_any_element()],
        (true, None) => vec![
            button("setup-commit-tool-versions", "Commit .tool-versions", false)
                .tooltip(tip("Shows the file first. Nothing is committed until you confirm."))
                .on_click(cx.listener(|this, _, _, cx| this.setup_preview_tool_versions(cx)))
                .into_any_element(),
        ],
        (false, _) => {
            let mut actions = next_buttons(1, &next, s, w, cx);
            if actions.is_empty() {
                actions.push(
                    button("setup-fork-box-replan", "Check again", false)
                        .tooltip(tip("Reads the project and its last commit again."))
                        .on_click(cx.listener(|this, _, _, cx| this.setup_replan(cx)))
                        .into_any_element(),
                );
            }
            actions
        }
        _ => Vec::new(),
    };
    let line = row(Mark::Problem, title, detail, actions);
    if s.tool_versions_preview.is_none() {
        return Some(line);
    }
    let commit = match (s.committing_tool_versions, s.planning, s.tool_versions_unseen()) {
        (true, _, _) => idle_button("setup-confirm-tool-versions", "Committing…", "The commit is being made.").into_any_element(),
        (_, true, _) => {
            idle_button("setup-confirm-tool-versions", "Reading the project…", "Coop is reading the project again.").into_any_element()
        }
        (_, _, Some(why)) => idle_button("setup-confirm-tool-versions", "Commit this file", why).into_any_element(),
        _ => button("setup-confirm-tool-versions", "Commit this file", true)
            .tooltip(tip("One commit named “Add .tool-versions” with only this file. No commit hook runs."))
            .on_click(cx.listener(|this, _, _, cx| this.setup_commit_tool_versions(cx)))
            .into_any_element(),
    };
    let cancel = button("setup-cancel-tool-versions", "Cancel", false)
        .tooltip(tip("Closes the preview. Nothing is committed."))
        .on_click(cx.listener(|this, _, _, cx| this.setup_close_tool_versions(cx)));
    let says = ".tool-versions as the commit would hold it. Your other changes, staged or not, stay as they are.";
    let preview = div()
        .px(px(18.))
        .pb(px(14.))
        .pl(px(50.))
        .flex()
        .flex_col()
        .gap(px(10.))
        .child(div().text_size(px(12.5)).text_color(theme::muted()).child(says))
        .child(diff_panel(shell, "setup-tool-versions-content", s.tool_versions_rows(), &s.tool_versions_scroll, cx))
        .child(div().flex().justify_end().gap(px(8.)).when(!s.committing_tool_versions, |d| d.child(cancel)).child(commit));
    Some(div().flex().flex_col().child(line).child(preview))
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
    div()
        .size_full()
        .relative()
        .child(
            uniform_list(id, rows.len(), cx.processor(move |_: &mut Shell, range: std::ops::Range<usize>, _, _| {
                range.map(|i| line(&drawn[i])).collect::<Vec<_>>()
            }))
            .with_width_from_item(widest(&rows))
            .with_horizontal_sizing_behavior(gpui::ListHorizontalSizingBehavior::Unconstrained)
            .track_scroll(scroll)
            .size_full(),
        )
        .child(shell.scroll(id).uniform_bar(scroll))
}

/// Whether the box has the project's languages: the last check, and the press that runs it.
/// `None` before the files are written and for a project with no language Coop knows.
fn tool_check_row(shell: &Shell, s: &Setup, w: &World, cx: &mut Context<Shell>) -> Option<Div> {
    let plan = s.plan.as_ref().filter(|p| p.set_up() && !p.stacks.is_empty())?;
    let title = "Tools in the agents' box";
    if s.checking_tools {
        return Some(row(Mark::Busy, title, "Running each language's version command in the box…", Vec::new()));
    }
    let check = s.tool_check.as_ref().or(plan.tool_check.as_ref());
    let label = "Check again";
    let stopped = matches!(s.step(w), Step::GetRuntime | Step::StartRuntime);
    let press = match stopped {
        true => idle_button("setup-check-tools", label, "Needs the container runtime to be running.").into_any_element(),
        false => button("setup-check-tools", label, false)
            .tooltip(tip("Runs each language's version command in the box, with no network. It builds nothing and changes no file."))
            .on_click(cx.listener(|this, _, _, cx| this.setup_check_tools(cx)))
            .into_any_element(),
    };
    if let Some(fix) = &s.fix {
        return Some(fix_rows(shell, s, fix, check, cx));
    }
    if let Some(why) = &s.tools_error {
        return Some(row(Mark::Problem, "The tools were not checked", why.clone(), vec![press]));
    }
    let Some(check) = check else {
        return Some(row(Mark::Todo, title, "Coop checks the tools automatically when the sandbox is ready.", Vec::new()));
    };
    let lines: Vec<String> = check.tools.iter().map(setup::tool_line).collect();
    // What coop names next for the tools the page does not fix by itself, as buttons.
    let mut next: Vec<setup::NextAction> = Vec::new();
    for tool in check.tools.iter().filter(|t| t.state != "found" && !(t.state == "missing" && t.option == "--pin-tools")) {
        for action in setup::next_actions(&tool.next) {
            // One Run the fix runs every tool's commands, in the order the tools are listed.
            if let (setup::NextAction::Run(steps), Some(setup::NextAction::Run(all))) =
                (&action, next.iter_mut().find(|a| matches!(a, setup::NextAction::Run(_))))
            {
                for step in steps {
                    if !all.contains(step) {
                        all.push(step.clone());
                    }
                }
                continue;
            }
            if !next.contains(&action) {
                next.push(action);
            }
        }
    }
    let mut actions = next_buttons(0, &next, s, w, cx);
    actions.push(press);
    if check.unchecked() {
        return Some(row(Mark::Todo, title, check.tools[0].reason.clone(), actions));
    }
    let (mark, title) = if check.ok { (Mark::Done, title) } else { (Mark::Problem, "The agents' box lacks a tool this project uses") };
    if !check.fixable().is_empty() {
        let fix = match (stopped, s.prepare.is_some() || s.base.is_some()) {
            _ if in_fork(s) => idle_button("setup-fix-tools", "Fix missing tools", IN_FORK).into_any_element(),
            (true, _) => {
                idle_button("setup-fix-tools", "Fix missing tools", "Needs the container runtime to be running.").into_any_element()
            }
            (_, true) => {
                idle_button("setup-fix-tools", "Fix missing tools", "Waits for the sandbox build that is running.").into_any_element()
            }
            _ => button("setup-fix-tools", "Fix missing tools", true)
                .tooltip(tip("Shows the files that change and the sandbox that is rebuilt. Nothing changes until you confirm."))
                .on_click(cx.listener(|this, _, _, cx| this.setup_fix_tools(cx)))
                .into_any_element(),
        };
        actions.insert(0, fix);
    }
    Some(row(mark, title, lines.join("\n"), actions))
}

/// The repair of the box's missing tools, at each of its stages: the changes for a yes, the
/// writing, the rebuild with its progress, the check after it, and where it stopped.
fn fix_rows(shell: &Shell, s: &Setup, fix: &ToolFix, check: Option<&setup::ToolCheck>, cx: &mut Context<Shell>) -> Div {
    let names = setup::list(&fix.tools);
    let close = |label: &'static str, cx: &mut Context<Shell>| {
        button("setup-close-fix", label, false)
            .tooltip(tip("Closes this. Check again stays on the line."))
            .on_click(cx.listener(|this, _, _, cx| this.setup_close_fix(cx)))
            .into_any_element()
    };
    match fix.stage {
        FixStage::Planning => row(Mark::Busy, format!("Adding {names} to the agents' box"), "Working out which files change…", Vec::new()),
        FixStage::Applying => row(Mark::Busy, format!("Adding {names} to the agents' box"), "Changing the files…", Vec::new()),
        FixStage::Building => {
            let step = s.prepare_progress();
            let waits = "A sandbox build that started earlier is running. When it ends, Coop builds again with the changed files.";
            let took = ran(s.prepare_at);
            let detail = match step {
                _ if fix.waits => waits.to_string(),
                Some((n, of)) => format!("Step {n} of {of}{took}. Then Coop checks the tools in the box."),
                None => format!("Starting{took}. Then Coop checks the tools in the box."),
            };
            let show = button("setup-show-prepare", "Show the build", false)
                .on_click(cx.listener(|this, _, _, cx| this.setup_show_prepare(cx)))
                .into_any_element();
            let mut actions = vec![show];
            if s.prepare.is_some() {
                actions.push(stop_build(2, false, shell, cx));
            }
            row_with(Mark::Busy, format!("Adding {names} to the agents' box"), detail, Some(progress_bar(step)), actions)
        }
        FixStage::Checking => {
            row(Mark::Busy, format!("Adding {names} to the agents' box"), "The sandbox is rebuilt. Checking the tools in it…", Vec::new())
        }
        FixStage::Failed => {
            let (title, why) = fix.note.clone().unwrap_or(("The tools were not added", String::new()));
            let mut actions = Vec::new();
            if fix.retry_build {
                actions.push(
                    button("setup-show-prepare", "Show the output", false)
                        .on_click(cx.listener(|this, _, _, cx| this.setup_show_prepare_output(cx)))
                        .into_any_element(),
                );
                actions.push(
                    button("setup-fix-build", "Try again", false)
                        .tooltip(tip("Builds the sandbox again, then checks the tools."))
                        .on_click(cx.listener(|this, _, _, cx| this.setup_fix_build(cx)))
                        .into_any_element(),
                );
            }
            actions.push(close("Close", cx));
            row(Mark::Problem, title, why, actions)
        }
        FixStage::Review => {
            let missing = |c: &setup::ToolCheck| c.fixable().iter().map(|t| format!("{}: missing", t.name)).collect();
            let lines: Vec<String> = check.map(missing).unwrap_or_default();
            // The build command is the one coop names once the files are changed, so it is named
            // when it runs; before that only the network mode it builds for is known.
            let network = s.check.as_ref().map(|c| c.network.as_str()).filter(|n| !n.is_empty());
            let from = fix.dockerfile().map(|file| format!(" from {file}")).unwrap_or_default();
            let mode = match network {
                Some(network) => format!("the build Coop names for its {network} networking"),
                None => "the build Coop names for its network mode, which Coop has not reported yet".into(),
            };
            let image = format!("Then the project's sandbox image is rebuilt{from} with {mode}, and the tools are checked in it.");
            // A change waiting for the answer below the list, not a problem of its own.
            let line = row(Mark::Todo, format!("Add {names} to the agents' box"), lines.join("\n"), Vec::new());
            let says = "These files change. Your other files stay as they are.";
            let panel = div()
                .px(px(18.))
                .pb(px(14.))
                .pl(px(50.))
                .flex()
                .flex_col()
                .gap(px(10.))
                .children(fix.note.clone().map(|(title, why)| notice(Tone::Warn, title, why)))
                .child(div().text_size(px(12.5)).text_color(theme::muted()).child(says))
                .child(diff_panel(shell, "setup-fix-content", fix.rows.clone(), &fix.scroll, cx))
                .child(div().text_size(px(12.5)).text_color(theme::body()).child(image));
            div().flex().flex_col().child(line).child(panel)
        }
    }
}

/// Coop's own box image, which this page builds by itself on a Mac that has none. A sign-in runs
/// in it, so its line is above the sign-in's. `None` when the Mac had the image already.
fn image_row(shell: &Shell, s: &Setup, cx: &mut Context<Shell>) -> Option<Div> {
    if !s.base_started {
        return None;
    }
    // Between the image's build and the network's, nothing runs for a moment: still building.
    if s.base.is_some() || (!s.base_failed && !s.base_network) {
        let step = s.base_progress();
        let took = ran(s.base_at);
        let detail = match step {
            Some((n, of)) => {
                format!("Step {n} of {of}{took}. The first build downloads several gigabytes and can take 15 minutes or more.")
            }
            None if s.base_network => format!("Checking that the network filter works on this Mac{took}."),
            None => format!("Starting{took}. The first build downloads several gigabytes and can take 15 minutes or more."),
        };
        let show = button("setup-show-build", "Show the build", false).on_click(cx.listener(|this, _, _, cx| this.setup_show_build(cx)));
        let mut actions = vec![show.into_any_element()];
        if s.base.is_some() {
            actions.push(stop_build(0, true, shell, cx));
        }
        return Some(row_with(Mark::Busy, "Building the sandbox image", detail, Some(progress_bar(step)), actions));
    }
    if s.base_failed && s.base_stopped {
        return Some(row(
            Mark::Todo,
            "The sandbox image build was stopped",
            "You stopped it. Start it again when you are ready. A sign-in or the first task builds it too.",
            vec![
                button("setup-show-build", "Show the output", false)
                    .on_click(cx.listener(|this, _, _, cx| this.setup_show_build(cx)))
                    .into_any_element(),
                button("setup-build-again", "Start again", false)
                    .on_click(cx.listener(|this, _, _, cx| this.setup_build_again(cx)))
                    .into_any_element(),
            ],
        ));
    }
    if s.base_failed {
        return Some(row(
            Mark::Problem,
            "The sandbox image was not built",
            "The build stopped before it finished. Its output says why. A sign-in or the first task builds it too.",
            vec![
                button("setup-show-build", "Show the output", false)
                    .on_click(cx.listener(|this, _, _, cx| this.setup_show_build(cx)))
                    .into_any_element(),
                button("setup-build-again", "Try again", false)
                    .on_click(cx.listener(|this, _, _, cx| this.setup_build_again(cx)))
                    .into_any_element(),
            ],
        ));
    }
    Some(row(Mark::Done, "Sandbox image", "Built. Sign-ins and agents run in it.", Vec::new()))
}

fn sandbox_row(shell: &Shell, s: &Setup, w: &World, cx: &mut Context<Shell>) -> Div {
    // A built image still starts no box of a service whose files are not on this Mac.
    let missing = w.projects.iter().find(|p| p.path == s.dir).and_then(|p| p.policy.as_ref()).map(|pol| pol.missing_files.as_slice());
    if let Some(missing) = missing.filter(|m| !m.is_empty() && s.sandbox_ready()) {
        let mut lines: Vec<String> = missing.iter().map(|(service, path)| format!("Service {service} needs {path}.")).collect();
        lines.push("Create them on this Mac. No box that uses the service starts until then.".into());
        let show = button("setup-show-folder", "Show the folder", false)
            .tooltip(tip("Shows the project's folder in Finder. Coop does not create the files."))
            .on_click(cx.listener(|this, _, _, cx| {
                if let Some(dir) = this.setup.as_ref().map(|s| s.dir.clone()) {
                    this.reveal(&dir, cx);
                }
            }));
        return row(Mark::Problem, "Files of the project's services are missing", lines.join("\n"), vec![show.into_any_element()]);
    }
    if s.sandbox_ready() {
        // The image alone does not start a task: a shallow clone is refused before any agent runs.
        let says = if s.plan.as_ref().is_some_and(|p| p.history_unreadable) {
            "Built and checked. A task can run once the full Git history is here."
        } else {
            "Built and checked. The first task starts at once."
        };
        return row(Mark::Done, "Project sandbox", says, Vec::new());
    }
    if s.reviewed_build.is_some() && !s.prepare_failed {
        return row(Mark::Busy, "Project sandbox", "Coop will build the reviewed toolchain as soon as the runtime is ready.", Vec::new());
    }
    if s.confirming {
        return row(Mark::Busy, "Checking the project sandbox", "The build ended. Coop checks that a run starts in it.", Vec::new());
    }
    if s.prepare.is_some() {
        let show = button("setup-show-prepare", "Show the build", false)
            .on_click(cx.listener(|this, _, _, cx| this.setup_show_prepare(cx)));
        let step = s.prepare_progress();
        let took = ran(s.prepare_at);
        let says = "Coop builds the images agents run in and checks their network rules. The first time downloads several gigabytes.";
        let detail = match step {
            Some((n, of)) => format!("Step {n} of {of}{took}. {says}"),
            None => format!("Starting{took}. {says}"),
        };
        let actions = vec![show.into_any_element(), stop_build(1, false, shell, cx)];
        return row_with(Mark::Busy, "Preparing the project sandbox", detail, Some(progress_bar(step)), actions);
    }
    let stopped = s.prepare_failed && s.prepare_stopped;
    let title = match () {
        _ if stopped => "The sandbox build was stopped",
        _ if s.prepare_failed => "The sandbox was not prepared",
        _ => "Project sandbox",
    };
    let detail = if stopped {
        "You stopped it. Start it again when you are ready."
    } else if s.prepare_failed {
        "Review the current build inputs before trying again."
    } else if s.base.is_some() {
        "Wait for the sandbox image above to finish building."
    } else if s.needs_build_approval() {
        "Preparing approves this project's current Dockerfile and build inputs. Review them before continuing."
    } else {
        "Coop builds the images agents run in. The first time downloads several gigabytes and can take 15 minutes or more."
    };
    let label = match () {
        _ if s.needs_build_approval() => "Approve and build",
        _ if stopped => "Start again",
        _ if s.prepare_failed => "Try again",
        _ => "Prepare now",
    };
    // The build needs the runtime and the project's files. It does not need an account.
    let why = match s.step(w) {
        _ if in_fork(s) => Some(IN_FORK),
        Step::GetRuntime | Step::StartRuntime => Some("Needs the container runtime to be running."),
        _ if s.base.is_some() => Some("Starts by itself when the sandbox image above is built."),
        _ if s.plan.as_ref().is_some_and(|p| p.set_up()) => None,
        _ => Some("Available once the project files are written."),
    };
    let press = match why {
        None => button("setup-prepare", label, false).on_click(cx.listener(|this, _, _, cx| this.setup_prepare(cx))).into_any_element(),
        Some(why) => idle_button("setup-prepare", label, why).into_any_element(),
    };
    row(if s.prepare_failed && !stopped { Mark::Problem } else { Mark::Todo }, title, detail, vec![press])
}

/// The files setup writes: what to choose, the list, and the open file's content.
fn review(shell: &Shell, s: &Setup, cx: &mut Context<Shell>) -> Option<Div> {
    let plan = s.plan.as_ref().filter(|p| s.reviewing && p.ready && s.writes(p))?;
    let instructions = instructions_row(shell, s, cx).map(|offer| panel().child(offer));
    let agents = plan.agents_available.iter().enumerate().map(|(i, agent)| {
        let (on, agent) = (plan.agents.contains(agent), agent.clone());
        toggle_chip(("setup-agent", i), setup::agent_name(&agent), None, on, theme::cyan())
            .child(agent_icon(&agent, RunKind::Run, 12., if on { theme::cyan() } else { theme::muted() }))
            .on_click(cx.listener(move |this, _, _, cx| this.setup_toggle_agent(&agent, cx)))
    });
    let services = plan.services_available.iter().enumerate().map(|(i, service)| {
        let (on, service) = (plan.services.contains(service), service.clone());
        let label = match service.as_str() {
            "postgres" => "PostgreSQL".to_string(),
            "redis" => "Redis".to_string(),
            other => other.to_string(),
        };
        toggle_chip(("setup-service", i), label, None, on, theme::cyan())
            .on_click(cx.listener(move |this, _, _, cx| this.setup_toggle_service(&service, cx)))
    });
    let choice = |label: &'static str, hint: &'static str, chips: Vec<AnyElement>| {
        div()
            .flex()
            .items_center()
            .gap(px(10.))
            .child(div().w(px(84.)).flex_none().text_size(px(12.5)).font_weight(FontWeight::MEDIUM).text_color(theme::body()).child(label))
            .child(div().flex().flex_wrap().gap(px(6.)).children(chips))
            .child(div().flex_1().min_w_0().text_size(px(12.)).text_color(theme::muted()).child(hint))
    };
    let open = s.open_file.clone();
    let list = div()
        .id("setup-files")
        .w(px(330.))
        .flex_none()
        .h_full()
        .overflow_y_scroll()
        .border_r_1()
        .border_color(theme::rule())
        .py(px(6.))
        .children(plan.files().enumerate().map(|(i, c)| {
            let on = open.as_deref() == Some(c.path.as_str());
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
            action(("setup-file", i))
                .h(px(28.))
                .mx(px(6.))
                .px(px(10.))
                .flex()
                .items_center()
                .gap(px(8.))
                .rounded(px(7.))
                .when(on, |d| d.bg(theme::white(0.08)))
                .hover(|s| s.bg(theme::white(0.06)))
                .font_family(MONO)
                .text_size(px(12.))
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
                        .text_size(px(11.))
                        .font_weight(FontWeight::MEDIUM)
                        .text_color(what.1)
                        .child(what.0),
                )
                .on_click(cx.listener(move |this, _, _, cx| this.setup_show_file(&path, cx)))
        }));
    let rows = s.open_rows();
    let shown = plan.files().find(|c| open.as_deref() == Some(c.path.as_str()));
    let content: AnyElement = match shown {
        Some(c) if c.kind == "link" => {
            empty(&format!("A link to {}", c.target), "It keeps one copy of the instructions for every agent.").into_any_element()
        }
        Some(c) if c.after.is_none() => empty("This file is not text", &c.path).into_any_element(),
        Some(_) if !rows.is_empty() => diff_content(shell, "setup-content", rows, &s.scroll, cx).into_any_element(),
        _ => empty("Choose a file", "").into_any_element(),
    };
    Some(
        div()
            .flex()
            .flex_col()
            .gap(px(12.))
            .children(instructions)
            .child(
                panel()
                    .px(px(18.))
                    .py(px(14.))
                    .flex()
                    .flex_col()
                    .gap(px(10.))
                    .child(choice(
                        "Agents",
                        "Each gets its own instructions and skills folder.",
                        agents.map(|c| c.into_any_element()).collect(),
                    ))
                    .child(choice(
                        "Services",
                        "A starter Compose file agents can start. Leave off if the project has its own.",
                        services.map(|c| c.into_any_element()).collect(),
                    ))
                    .child(div().text_size(px(12.5)).text_color(theme::body())
                        .child("Coop commits the files it writes. Files with earlier edits stay uncommitted."))
                    .when_some(s.build_offer(), |d, (_, pins)| {
                        d.child(div().text_size(px(12.5)).text_color(theme::body())
                            .child("This also approves the generated Dockerfile and these .tool-versions for a build with ordinary network access."))
                            .child(div().font_family(MONO).text_size(px(12.)).child(pins.trim_end().to_string()))
                    })
                    .children((!plan.effects.is_empty()).then(|| {
                        div().pt(px(4.)).flex().flex_col().gap(px(3.)).children(plan.effects.iter().map(|e| {
                            div()
                                .flex()
                                .gap(px(8.))
                                .text_size(px(12.5))
                                .text_color(theme::body())
                                .child(div().text_color(theme::muted()).child("+"))
                                .child(e.clone())
                        }))
                    })),
            )
            // What the box cannot build has its own line in the list above.
            .children(
                plan.notices
                    .iter()
                    .filter(|(title, _)| !title.starts_with("Agents cannot build"))
                    // The offer for the kept AGENTS.md has its own line there too, with a button.
                    .filter(|(title, _)| !(plan.instructions.is_some() && title == "Coop kept your AGENTS.md"))
                    .map(|(title, detail)| notice(Tone::Warn, title.clone(), detail.clone())),
            )
            .child(panel().h(px(380.)).overflow_hidden().flex().child(list).child(div().flex_1().min_w_0().h_full().child(content))),
    )
}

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
        .text_size(px(12.))
        .whitespace_nowrap()
        .overflow_hidden();
    let number = |n: Option<u32>| {
        div()
            .w(px(44.))
            .flex_none()
            .pr(px(8.))
            .text_align(gpui::TextAlign::Right)
            .text_color(theme::white(0.28))
            .child(n.map(|n| n.to_string()).unwrap_or_default())
    };
    match r.kind {
        RowKind::File => base.into_any_element(),
        RowKind::Hunk => {
            base.px(px(14.)).bg(alpha(theme::cyan(), 0.06)).text_color(theme::muted()).child(r.text.clone()).into_any_element()
        }
        RowKind::Note => base.px(px(14.)).font_family(theme::SANS).text_color(theme::muted()).child(r.text.clone()).into_any_element(),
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
                .child(div().text_color(if kind == RowKind::Context { theme::body() } else { theme::text() }).child(r.text.clone()))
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
            .gap(px(10.))
            .child(HERO.button("setup-close-fix", "Cancel", false).on_click(cx.listener(|this, _, _, cx| this.setup_close_fix(cx))))
            .child(
                HERO.button("setup-confirm-fix", "Change the files and rebuild", true)
                    .tooltip(tip("Writes exactly these changes, rebuilds the sandbox, then checks the tools."))
                    .on_click(cx.listener(|this, _, _, cx| this.setup_confirm_fix(cx))),
            );
    }
    let step = s.step(w);
    let primary: AnyElement = match step {
        Step::Reading => {
            HERO.idle("setup-next", "Reading the project…", "Coop is reading the folder.").into_any_element()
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
        Step::GetRuntime if s.check.as_ref().is_some_and(|check| check.runtime_name == "container") => {
            HERO.button("setup-next", "Apple Container setup", true)
                .on_click(cx.listener(|_, _, _, cx| cx.open_url("https://github.com/apple/container")))
                .into_any_element()
        }
        Step::GetRuntime if w.runtime_issue == Some(RuntimeIssue::MissingContainer) => HERO.button("setup-next", "Get Apple Container", true)
            .on_click(cx.listener(|_, _, _, cx| cx.open_url("https://github.com/apple/container/releases")))
            .into_any_element(),
        Step::GetRuntime => HERO.button("setup-next", "Get OrbStack", true)
            .on_click(cx.listener(|_, _, _, cx| cx.open_url("https://orbstack.dev/download")))
            .into_any_element(),
        Step::StartRuntime => match setup::runtime_app() {
            Some(_) => HERO.button("setup-next", "Start the runtime", true)
                .on_click(cx.listener(|this, _, _, cx| this.setup_start_runtime(cx)))
                .into_any_element(),
            None => HERO.idle("setup-next", "Waiting for a runtime", "Start the runtime, and this page continues by itself.")
                .into_any_element(),
        },
        Step::Connect if s.sign_in_waits() => {
            HERO.idle("setup-next", "Building the sandbox…", "The sign-in runs in the sandbox. It is ready when the build above ends.")
                .into_any_element()
        }
        Step::Connect => match &s.login {
            Some((agent, _)) => {
                let agent = agent.clone();
                HERO.button("setup-next", "Show the sign-in", false)
                    .tooltip(tip("Opens the panel of the sign-in that is running."))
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
                    .tooltip(tip(format!("Signs in to {}. The other agents are on the line above.", setup::agent_name(&first))))
                    .on_click(cx.listener(move |this, _, _, cx| this.setup_connect(&first, cx)))
                    .into_any_element()
            }
        },
        // A fork's folder is set up through its checkout, which the Git line opens.
        Step::Write | Step::Prepare | Step::Open if in_fork(s) => {
            let label = match step {
                Step::Write => "Write and commit",
                Step::Prepare => "Prepare the sandbox",
                _ => "Open the project",
            };
            HERO.idle("setup-next", label, IN_FORK).into_any_element()
        }
        Step::Write if s.plan_error.is_some() => {
            HERO.button("setup-next", "Try again", true).on_click(cx.listener(|this, _, _, cx| this.setup_replan(cx))).into_any_element()
        }
        Step::Write if s.applying || s.planning => {
            HERO.idle("setup-next", "Working…", "Coop is reading or writing the project files.").into_any_element()
        }
        // The files are written only after they were on screen.
        Step::Write if !s.reviewing => {
            HERO.button("setup-next", "Look at the files", true).on_click(cx.listener(|this, _, _, cx| this.setup_review(cx))).into_any_element()
        }
        Step::Write if s.instructions_preview.is_some() => {
            HERO.idle("setup-next", "Review AGENTS.md", "Accept or cancel the preview first.").into_any_element()
        }
        Step::Write => {
            let review = s.review_action();
            let label = if review.as_ref().is_some_and(|r| r.build.is_some()) { "Write, commit and build" } else { "Write and commit" };
            HERO.button("setup-next", label, true)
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
            HERO.button("setup-next", if s.needs_build_approval() { "Approve and build" } else { "Prepare the sandbox" }, true).on_click(cx.listener(|this, _, _, cx| this.setup_prepare(cx))).into_any_element()
        }
        Step::Open => HERO.button("setup-next", "Open the project", true)
            .on_click(cx.listener(|this, _, window, cx| this.setup_finish(window, cx)))
            .into_any_element(),
    };
    div()
        .flex()
        .items_center()
        .gap(px(10.))
        // Nothing is left to work out once the files are written.
        .when(!s.plan.as_ref().is_some_and(|p| p.done()), |d| d.child(
            action("setup-prompt")
                .flex()
                .items_center()
                .gap(px(6.))
                .text_size(px(12.5))
                .font_weight(FontWeight::MEDIUM)
                .text_color(theme::cyan())
                .hover(|s| s.text_color(theme::text()))
                .tooltip(tip("For a project with an unusual build: copies a message for a coding agent you already use. It works out the setup and shows it to you through the same preview."))
                .child(icon("copy", 13., theme::cyan()))
                .child("Copy a setup prompt for my agent")
                .on_click(cx.listener(|this, _, _, cx| this.copy_setup_prompt(cx))),
        ))
        .child(div().flex_1())
        // The page's title scrolls away under the files. What they are written to stays in view.
        .when(s.reviewing && matches!(step, Step::Write), |d| {
            let to = format!("To {}", s.name);
            d.child(div().min_w_0().overflow_hidden().whitespace_nowrap().text_size(px(12.5)).text_color(theme::muted()).child(to))
        })
        // Once the files are there the project works; preparing the sandbox can wait for the first task.
        .when(matches!(step, Step::Prepare) && !in_fork(s), |d| {
            d.child(HERO.button("setup-skip", "Open the project", false).on_click(cx.listener(|this, _, window, cx| this.setup_finish(window, cx))))
        })
        .child(primary)
}

/// Where the open file list is among the children of the setup page.
pub const FILES_ITEM: usize = 1;

fn page(shell: &Shell, s: &Setup, w: &World, cx: &mut Context<Shell>) -> Div {
    let home = std::env::var("HOME").unwrap_or_default();
    let shown = match s.dir.strip_prefix(&home) {
        Some(rest) if !home.is_empty() => format!("~{rest}"),
        _ => s.dir.clone(),
    };
    let found = s.plan.as_ref().map(setup::found).unwrap_or_default();
    let wide = s.reviewing && s.plan.as_ref().is_some_and(|p| p.ready && s.writes(p));
    let body = div()
        .w_full()
        .max_w(px(if wide { 1040. } else { 760. }))
        .flex()
        .flex_col()
        .gap(px(16.))
        .child(
            div()
                .flex()
                .items_center()
                .gap(px(10.))
                .child(
                    icon_button(
                        "setup-back",
                        "left",
                        if s.base.is_some() || s.prepare.is_some() {
                            "Back. Nothing more is written. The build keeps running in its tab below."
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
                            div()
                                .font_family(DISPLAY)
                                .text_size(px(22.))
                                .line_height(px(28.))
                                .font_weight(FontWeight::SEMIBOLD)
                                .text_color(theme::text())
                                .child(format!("Set up {}", s.name)),
                        )
                        .child(
                            div()
                                .font_family(MONO)
                                .text_size(px(12.))
                                .text_color(theme::muted())
                                .overflow_hidden()
                                .whitespace_nowrap()
                                .child(shown),
                        ),
                ),
        )
        .when(!found.is_empty(), |d| d.child(div().text_size(px(13.5)).text_color(theme::body()).child(found)))
        .child(
            panel()
                .flex()
                .flex_col()
                .child(git_row(s, cx))
                .child(divider())
                .child(runtime_row(s, w, cx))
                .children(image_row(shell, s, cx).map(|r| div().flex().flex_col().child(divider()).child(r)))
                .child(divider())
                .child(account_row(s, w, cx))
                .child(divider())
                .child(files_row(s, cx))
                .children(tools_row(s, cx).map(|r| div().flex().flex_col().child(divider()).child(r)))
                .when(!wide, |d| d.children(instructions_row(shell, s, cx).map(|r| div().flex().flex_col().child(divider()).child(r))))
                .children(commit_row(s, cx).map(|r| div().flex().flex_col().child(divider()).child(r)))
                .children(fork_box_row(shell, s, w, cx).map(|r| div().flex().flex_col().child(divider()).child(r)))
                .child(divider())
                .child(sandbox_row(shell, s, w, cx))
                .children(tool_check_row(shell, s, w, cx).map(|r| div().flex().flex_col().child(divider()).child(r))),
        )
        .children(s.apply_error.clone().map(|(title, why)| notice(Tone::Fail, title, why)));
    let width = if wide { 1040. } else { 760. };
    // Its own child of the page, so the page can scroll to it.
    let files = review(shell, s, cx).map(|r| div().w_full().max_w(px(width)).pt(px(16.)).flex().flex_col().gap(px(16.)).child(r));
    let scrolling = div()
        .id("setup-page")
        .size_full()
        .overflow_y_scroll()
        // Clear of the window's own buttons, which sit over the top left corner.
        .pt(px(56.))
        .pb(px(20.))
        .px(px(28.))
        .flex()
        .flex_col()
        .items_center()
        .child(body)
        .children(files)
        .scrolled(&shell.scroll("setup-page"));
    // The button that does the next thing stays in view however long the page is.
    div().flex_1().min_h_0().flex().flex_col().child(div().flex_1().min_h_0().child(scrolling)).child(
        div()
            .flex_none()
            .px(px(28.))
            .py(px(14.))
            .border_t_1()
            .border_color(theme::rule())
            .flex()
            .justify_center()
            .child(footer(s, w, cx).w_full().max_w(px(width))),
    )
}
