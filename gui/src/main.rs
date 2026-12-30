//! co:op's desktop window. It shows what the `coop` on this machine reports:
//! what runs, what waits for a person, what each box reaches. It saves
//! its drafts and navigation state locally.

mod acp;
mod acp_host;
mod approve;
mod brief;
mod changes;
mod charts;
mod controls;
mod demo;
mod diagnostics;
mod files;
mod git;
mod glyph;
mod guide;
mod history;
mod housekeeping;
#[cfg(feature = "shots")]
mod icon_sheet;
mod input;
mod keys;
mod links;
mod live;
mod loadout;
mod markdown;
mod model;
mod net_rule;
mod onboard;
mod panels;
mod picture;
mod svg_picture;
mod pieces;
mod presets;
mod probes;
mod queue;
mod scroll;
mod search;
mod selftest;
mod setup;
mod shelltool;
mod shot_diff;
mod start;
mod suggest;
mod theme;
mod ui;
mod updater;
mod views;
mod voice;

use std::sync::Arc;
use std::time::Duration;

use gpui::{
    Action, App, Bounds, Global, KeyBinding, Menu, MenuItem, TitlebarOptions, WindowBounds, WindowHandle, WindowOptions, actions, point,
    prelude::*, px, size,
};
use gpui_platform::application;

use model::Shared;
use ui::{Mode, Page, Shell};

actions!(
    coop_gui,
    [
        FocusNext,
        NextPanel,
        PreviousPanel,
        RowMenu,
        ToggleList,
        FocusPrevious,
        AskAgent,
        Quit,
        CloseWindow,
        GoOverview,
        GoNeeds,
        GoTasks,
        GoReview,
        GoNetwork,
        GoBoxes,
        GoAccounts,
        GoLoadout,
        PreviousPage,
        NextPage,
        PreviousView,
        NextView,
        OpenProject,
        InstallCommand,
        AboutCoop,
        Settings,
        CheckForUpdates,
        Diagnostics,
        ShowLogs,
        Documentation,
        ReportIssue,
        RemoveCommand,
        GoBack,
        GoForward,
        Dismiss,
        ZoomIn,
        ZoomOut,
        ZoomFit,
        StepLeft,
        StepFirst,
        StepLast,
        StepPageUp,
        StepPageDown,
        StepRight,
        StepUp,
        PreviousChange,
        NextChange,
        PickStep,
        PickRun,
        MoveUp,
        MoveDown,
        LineUp,
        LineDown,
        LineUpMore,
        LineDownMore,
        LineCopy,
        LineComment,
        StepDown,
        OpenStep,
        NextUnviewed,
        QuickSwitch,
        CopyDebugInfo,
        NewTask,
        SendOrApprove,
        NextNeed,
        Refresh,
        Find,
        Minimize,
        Zoom,
        Shortcuts
    ]
);

/// The one window, so a menu item or a shortcut can reach its view.
struct Main(WindowHandle<Shell>);

impl Global for Main {}

/// Runs `f` on the window's view once the current event is finished. A key
/// press is handled while the window is already borrowed, so the view cannot
/// be reached until that is over.
fn with_shell(cx: &mut App, f: impl FnOnce(&mut Shell, &mut gpui::Context<Shell>) + 'static) {
    cx.defer(move |cx| {
        if let Some(window) = cx.try_global::<Main>().map(|m| m.0) {
            let _ = window.update(cx, |shell, _, cx| f(shell, cx));
        }
    });
}

fn with_window(cx: &mut App, f: impl FnOnce(&mut Shell, &mut gpui::Window, &mut gpui::Context<Shell>) + 'static) {
    cx.defer(move |cx| {
        if let Some(window) = cx.try_global::<Main>().map(|m| m.0) {
            let _ = window.update(cx, |shell, window, cx| f(shell, window, cx));
        }
    });
}

fn go_on<A: Action>(cx: &mut App, page: Page) {
    // A page shortcut pressed on the welcome page or during a first project's setup would
    // throw that page away, so it does nothing there.
    cx.on_action(move |_: &A, cx| {
        with_shell(cx, move |shell, cx| {
            if !shell.is_bare() {
                shell.go_by_key(page, cx)
            }
        })
    });
}

/// What the packaged app carries, for the release build's own check: no window is opened.
fn check_bundle() -> i32 {
    let Some(dir) = live::bundle_dir() else {
        println!("not an app bundle: this binary runs the coop on the PATH");
        return 1;
    };
    let mut missing = 0;
    for program in ["coop", "coop-network-history"] {
        let path = dir.join(program);
        let present = path.is_file();
        missing += usize::from(!present);
        println!("{program}: {}", if present { path.display().to_string() } else { "missing".into() });
    }
    let version = std::process::Command::new(dir.join("coop")).arg("version").output().ok();
    let version = version.map(|o| String::from_utf8_lossy(&o.stdout).lines().next().unwrap_or_default().to_string()).unwrap_or_default();
    println!("coop version: {}", if version.is_empty() { "none" } else { &version });
    missing += usize::from(version.is_empty());
    println!("app: {}", updater::app_version());
    println!("updater: {}", if updater::Updater::available() { "Sparkle" } else { "none" });
    i32::from(missing > 0)
}

/// The window's own keys. The shortcut guide (`guide`) shows these, so it cannot drift from them.
fn window_keys() -> Vec<KeyBinding> {
    vec![
        KeyBinding::new("tab", FocusNext, None),
        KeyBinding::new("shift-tab", FocusPrevious, None),
        KeyBinding::new("ctrl-tab", NextPanel, None),
        KeyBinding::new("ctrl-shift-tab", PreviousPanel, None),
        KeyBinding::new("ctrl-enter", RowMenu, None),
        KeyBinding::new("cmd-,", Settings, None),
        KeyBinding::new("cmd-q", Quit, None),
        KeyBinding::new("cmd-j", AskAgent, None),
        KeyBinding::new("cmd-p", QuickSwitch, None),
        KeyBinding::new("cmd-shift-u", NextUnviewed, None),
        KeyBinding::new("cmd-w", CloseWindow, None),
        KeyBinding::new("cmd-n", NewTask, None),
        KeyBinding::new("cmd-shift-n", NextNeed, None),
        KeyBinding::new("cmd-r", Refresh, None),
        KeyBinding::new("cmd-f", Find, None),
        KeyBinding::new("cmd-m", Minimize, None),
        KeyBinding::new("cmd-/", Shortcuts, None),
        // Cmd and Return, so it also works from the answer field, where Return starts a new line.
        KeyBinding::new("cmd-enter", SendOrApprove, None),
        KeyBinding::new("cmd-o", OpenProject, None),
        KeyBinding::new("ctrl-1", GoOverview, None),
        KeyBinding::new("ctrl-2", GoNeeds, None),
        KeyBinding::new("ctrl-3", GoTasks, None),
        KeyBinding::new("ctrl-4", GoReview, None),
        KeyBinding::new("ctrl-5", GoLoadout, None),
        KeyBinding::new("ctrl-6", GoNetwork, None),
        KeyBinding::new("ctrl-7", GoBoxes, None),
        KeyBinding::new("ctrl-8", GoAccounts, None),
        // Shift with [ arrives as "{" on some layouts and as shift-[ on others; the second form is
        // bound last so the guide shows it.
        KeyBinding::new("cmd-{", PreviousPage, None),
        KeyBinding::new("cmd-}", NextPage, None),
        KeyBinding::new("cmd-shift-[", PreviousPage, None),
        KeyBinding::new("cmd-shift-]", NextPage, None),
        KeyBinding::new("ctrl-[", PreviousView, None),
        KeyBinding::new("ctrl-]", NextView, None),
        KeyBinding::new("cmd-[", GoBack, None),
        KeyBinding::new("cmd-\\", ToggleList, None),
        KeyBinding::new("cmd-]", GoForward, None),
        KeyBinding::new("escape", Dismiss, None),
        KeyBinding::new("cmd-=", ZoomIn, None),
        KeyBinding::new("cmd--", ZoomOut, None),
        KeyBinding::new("cmd-0", ZoomFit, None),
        KeyBinding::new("left", StepLeft, None),
        KeyBinding::new("right", StepRight, None),
        KeyBinding::new("up", StepUp, None),
        KeyBinding::new("down", StepDown, None),
        KeyBinding::new("home", StepFirst, None),
        KeyBinding::new("end", StepLast, None),
        KeyBinding::new("pageup", StepPageUp, None),
        KeyBinding::new("pagedown", StepPageDown, None),
        // Up and Down in the viewer opened from the Screens view go to other pictures: the changes
        // of one comparison take Command with them, in every viewer.
        KeyBinding::new("cmd-up", PreviousChange, None),
        KeyBinding::new("cmd-down", NextChange, None),
        KeyBinding::new("enter", OpenStep, None),
        // After the window's own arrows: of two bindings that match, the later one wins.
        KeyBinding::new("up", LineUp, Some("Diff")),
        KeyBinding::new("down", LineDown, Some("Diff")),
        KeyBinding::new("enter", LineComment, Some("Diff")),
        KeyBinding::new("shift-up", LineUpMore, Some("Diff")),
        KeyBinding::new("shift-down", LineDownMore, Some("Diff")),
        KeyBinding::new("cmd-c", LineCopy, Some("Diff")),
        // Only with the keyboard in a list: Space in a text field types a space.
        KeyBinding::new("space", PickStep, Some("List")),
        KeyBinding::new("shift-space", PickRun, Some("List")),
        KeyBinding::new("alt-up", MoveUp, Some("List")),
        KeyBinding::new("alt-down", MoveDown, Some("List")),
    ]
}

/// What the palette can run besides opening something: each is an action the window already has,
/// so its key, when it has one, is read from the keymap and shown beside it.
pub fn palette_commands() -> Vec<(&'static str, Box<dyn Action>)> {
    fn c(label: &'static str, action: impl Action) -> (&'static str, Box<dyn Action>) {
        (label, Box::new(action))
    }
    vec![
        c("New task", NewTask),
        c("Ask the Super Agent", AskAgent),
        c("Open the next thing that needs you", NextNeed),
        c("Go to Overview", GoOverview),
        c("Go to Needs you", GoNeeds),
        c("Go to Tasks", GoTasks),
        c("Go to Review", GoReview),
        c("Go to Loadout", GoLoadout),
        c("Go to Network", GoNetwork),
        c("Go to Boxes", GoBoxes),
        c("Go to Accounts", GoAccounts),
        c("Go back", GoBack),
        c("Go forward", GoForward),
        c("Search this page", Find),
        c("Hide or show the side list", ToggleList),
        c("Add a project", OpenProject),
        c("Refresh", Refresh),
        c("Settings", Settings),
        c("Keyboard shortcuts", Shortcuts),
        c("Check for updates", CheckForUpdates),
        c("Diagnostics", Diagnostics),
        c("Show logs", ShowLogs),
        c("Documentation", Documentation),
        c("Report an issue", ReportIssue),
    ]
}

/// One line of the shortcut guide: what it does, and the actions whose keys show beside it.
pub type GuideRow = (&'static str, Vec<Box<dyn Action>>);

/// The shortcut guide, in groups. Only the words are written here: each key is read from the
/// keymap when the guide opens, and a test checks that every window key has its line.
pub fn guide() -> Vec<(&'static str, Vec<GuideRow>)> {
    fn row(label: &'static str, actions: Vec<Box<dyn Action>>) -> GuideRow {
        (label, actions)
    }
    vec![
        (
            "Go",
            vec![
                row(
                    "Pages",
                    vec![
                        Box::new(GoOverview),
                        Box::new(GoNeeds),
                        Box::new(GoTasks),
                        Box::new(GoReview),
                        Box::new(GoLoadout),
                        Box::new(GoNetwork),
                        Box::new(GoBoxes),
                        Box::new(GoAccounts),
                    ],
                ),
                row("Previous or next page", vec![Box::new(PreviousPage), Box::new(NextPage)]),
                row("Previous or next Tasks view", vec![Box::new(PreviousView), Box::new(NextView)]),
                row("Back and forward", vec![Box::new(GoBack), Box::new(GoForward)]),
                row("Move a project", vec![Box::new(MoveUp), Box::new(MoveDown)]),
                row("Search and commands", vec![Box::new(QuickSwitch)]),
                row("Super Agent", vec![Box::new(AskAgent)]),
                row("Next thing for you", vec![Box::new(NextNeed)]),
            ],
        ),
        (
            "Tasks",
            vec![
                row("New task", vec![Box::new(NewTask)]),
                row("Select", vec![Box::new(PickStep)]),
                row("Select up to here", vec![Box::new(PickRun)]),
                row("Close", vec![Box::new(Dismiss)]),
                row("Move in a menu or list", vec![Box::new(StepUp), Box::new(StepDown)]),
                row("First or last row", vec![Box::new(StepFirst), Box::new(StepLast)]),
                row("Ten rows up or down", vec![Box::new(StepPageUp), Box::new(StepPageDown)]),
                row("Open", vec![Box::new(OpenStep)]),
            ],
        ),
        (
            "Review",
            vec![
                row("Next file to review", vec![Box::new(NextUnviewed)]),
                row("Show or hide the list", vec![Box::new(ToggleList)]),
                row("Previous or next line", vec![Box::new(LineUp), Box::new(LineDown)]),
                row("Select more lines", vec![Box::new(LineUpMore), Box::new(LineDownMore)]),
                row("Comment, copy", vec![Box::new(LineComment), Box::new(LineCopy)]),
            ],
        ),
        (
            "Screens",
            vec![
                row("Previous or next screenshot", vec![Box::new(StepLeft), Box::new(StepRight)]),
                row("Previous or next pair", vec![Box::new(StepUp), Box::new(StepDown)]),
                row("Previous or next change", vec![Box::new(PreviousChange), Box::new(NextChange)]),
                row("Comment on the change", vec![Box::new(OpenStep)]),
                row("Zoom in, zoom out, fit", vec![Box::new(ZoomIn), Box::new(ZoomOut), Box::new(ZoomFit)]),
            ],
        ),
        (
            "Messages",
            vec![
                row("Send", vec![Box::new(input::Submit)]),
                row("New line", vec![Box::new(input::NewLine)]),
                row("Send an answer or approve", vec![Box::new(SendOrApprove)]),
                row("Undo and redo", vec![Box::new(input::Undo), Box::new(input::Redo)]),
                row("Cut, copy, paste", vec![Box::new(input::Cut), Box::new(input::Copy), Box::new(input::Paste)]),
                row("Select all", vec![Box::new(input::SelectAll)]),
            ],
        ),
        (
            "Window",
            vec![
                row("Search this page", vec![Box::new(Find)]),
                row("Refresh", vec![Box::new(Refresh)]),
                row("Open a project", vec![Box::new(OpenProject)]),
                row("Close, then the window", vec![Box::new(CloseWindow)]),
                row("Minimize", vec![Box::new(Minimize)]),
                row("Settings", vec![Box::new(Settings)]),
                row("This list", vec![Box::new(Shortcuts)]),
                row("Quit", vec![Box::new(Quit)]),
            ],
        ),
    ]
}

#[cfg(test)]
mod step_tests {
    use super::*;

    #[test]
    fn an_unknown_step_is_named_and_a_known_list_passes() {
        assert_eq!(unknown_step("click=696x238,wiat=600,hover=1x2", Some(','), '=', TASK_STEPS), Some("wiat"));
        assert_eq!(unknown_step("clik=10x10", Some(','), '=', TASK_STEPS), Some("clik"));
        assert_eq!(unknown_step("bogus:secret", None, ':', DO_STEPS), Some("bogus"));
        // A comma inside typed text ends the step, so the rest is refused instead of lost.
        assert_eq!(unknown_step("type=Hello, world", Some(','), '=', TASK_STEPS), Some(" world"));
        assert_eq!(unknown_step("click=1x2,wait=600,then-say=hi,grow,backlog,", Some(','), '=', TASK_STEPS), None);
        let every = TASK_STEPS.iter().map(|n| format!("{n}=1")).collect::<Vec<_>>().join(",");
        assert_eq!(unknown_step(&every, Some(','), '=', TASK_STEPS), None);
        assert_eq!(unknown_step("settings:reader", None, ':', DO_STEPS), None);
        assert!(DO_STEPS.iter().all(|n| unknown_step(n, None, ':', DO_STEPS).is_none()));
    }

    /// `TASK_STEPS` and `DO_STEPS` hold exactly the names the code reads: the arms of the two
    /// matches, the step loop's kinds and the named lookups. A step added to the code and not to
    /// the list would be refused; a name the code no longer reads would still pass.
    #[test]
    fn every_step_the_code_reads_is_known() {
        let source = include_str!("main.rs");
        let quoted = |text: &str| -> Vec<String> { text.split('"').skip(1).step_by(2).map(String::from).collect() };
        let (mut tasks, mut does) = (Vec::new(), Vec::new());
        for line in source.lines() {
            let arm = line.trim_start();
            let indent = line.len() - arm.len();
            if !(arm.starts_with("(\"") || (arm.starts_with('(') && arm.contains(" @ (\""))) {
                continue;
            }
            let Some((head, _)) = arm.split_once(" =>") else { continue };
            let head = head.split(" if ").next().unwrap_or(head);
            // Only the first element of each tuple names the step.
            let names = head.split(") | (").flat_map(|t| quoted(t.split_once("\",").map_or(t, |(n, _)| n)));
            match indent {
                28 => tasks.extend(names),
                20 => does.extend(names),
                _ => {}
            }
        }
        // The step loop's kinds, up to the click buttons' match, which ends the loop's names.
        let step_loop = source.rsplit("for step in steps.split(',') {").next().and_then(|s| s.split("_ => continue").next()).unwrap_or("");
        let names_in = |text: &str, open: &str, close: &str| -> Vec<String> {
            let names = text.split(open).skip(1).filter_map(|part| part.split_once(close).map(|(n, _)| n.to_string()));
            names.filter(|n| !n.contains(['"', ' ', '\n'])).collect()
        };
        tasks.extend(names_in(step_loop, "kind == \"", "\""));
        let buttons = step_loop.rsplit("let button = match kind {").next().unwrap_or("");
        tasks.extend(buttons.lines().filter_map(|l| l.trim_start().strip_prefix('"')?.split_once('"').map(|(n, _)| n.to_string())));
        for (open, close) in [("strip_prefix(\"", "=\")"), ("after(\"", "=\")"), ("k == \"", "\"")] {
            tasks.extend(names_in(source, open, close));
        }
        tasks.retain(|n| n != "window");
        assert!(tasks.len() > 150 && does.len() > 12, "the scan lost the matches: {} and {}", tasks.len(), does.len());
        for name in &tasks {
            assert!(TASK_STEPS.contains(&name.as_str()), "COOP_GUI_TASKS reads {name:?} but TASK_STEPS lacks it");
        }
        for name in &does {
            assert!(DO_STEPS.contains(&name.as_str()), "COOP_GUI_DO reads {name:?} but DO_STEPS lacks it");
        }
        for name in TASK_STEPS {
            assert!(tasks.iter().any(|n| n == name), "TASK_STEPS has {name:?}, which no code reads");
        }
        for name in DO_STEPS {
            assert!(does.iter().any(|n| n == name), "DO_STEPS has {name:?}, which no code reads");
        }
    }
}

#[cfg(test)]
mod key_tests {
    use super::*;

    fn bound(binding: &KeyBinding, key: &'static str) -> bool {
        gpui::Keystroke::parse(key).is_ok_and(|k| binding.match_keystrokes(&[k]) == Some(false))
    }

    /// Every window key has a line in the guide, and every line in it has a key, so the guide
    /// cannot leave a key out or keep one that is gone.
    #[test]
    fn the_guide_covers_every_window_key() {
        let lines: Vec<&str> = guide().iter().flat_map(|(_, rows)| rows.iter().flat_map(|(_, a)| a.iter().map(|a| a.name()))).collect();
        // The guide's first group is the key table's (`keys::EVERYWHERE`), which has these.
        let table = |name: &str| keys::EVERYWHERE_ACTIONS.iter().any(|a| name.ends_with(a));
        for binding in window_keys() {
            let name = binding.action().name();
            assert!(lines.contains(&name) || table(name), "{name} has no line in the guide");
        }
        let keys: Vec<&str> = window_keys().iter().chain(input::keys().iter()).map(|b| b.action().name()).collect();
        for line in lines {
            assert!(keys.contains(&line), "the guide lists {line}, which has no key");
        }
    }

    /// A key without Cmd would fire while a text field has the cursor: only these move focus or
    /// close, and a text field takes the ones it has a use for first. The page keys are Control
    /// with a digit, which a text field has no use for. Return opens a chosen need
    /// only with no button or field focused, and otherwise goes on to them. The keys for daily
    /// actions carry Cmd and take no key the app or its text fields already had.
    #[test]
    fn daily_keys_carry_cmd_and_shadow_nothing() {
        let plain = ["tab", "shift-tab", "escape", "left", "right", "up", "down", "enter", "home", "end", "pageup", "pagedown"];
        for binding in window_keys().iter().filter(|b| b.predicate().is_none()) {
            let cmd = binding.keystrokes().iter().all(|k| k.modifiers().platform);
            // Control with a digit types nothing in a text field and is no editing key there.
            let page = binding.keystrokes().iter().all(|k| k.modifiers().control && k.key().len() == 1 && k.key().as_bytes()[0].is_ascii_digit());
            // Control-Tab moves between the window's panels: a text field has no use for it either.
            // Control-Return is "right-click, by key": the row's menu.
            let panel = binding.keystrokes().iter().all(|k| k.modifiers().control && matches!(k.key(), "tab" | "enter"));
            // Control with a square bracket steps through the Tasks views: it types nothing in a text field.
            let view = binding.keystrokes().iter().all(|k| k.modifiers().control && matches!(k.key(), "[" | "]"));
            assert!(cmd || page || panel || view || plain.iter().any(|k| bound(binding, k)), "{} has no Cmd", binding.action().name());
        }
        let all: Vec<KeyBinding> = window_keys().into_iter().chain(input::keys()).collect();
        for key in ["cmd-n", "cmd-shift-n", "cmd-r", "cmd-f", "cmd-m", "cmd-/", "cmd-enter", "cmd-w"] {
            assert_eq!(all.iter().filter(|b| bound(b, key)).count(), 1, "{key} is bound more than once");
        }
    }
}

fn menus_and_keys(cx: &mut App, checks_available: bool) {
    cx.on_action(|_: &FocusNext, cx| with_window(cx, |shell, window, cx| shell.tab(true, window, cx)));
    cx.on_action(|_: &FocusPrevious, cx| with_window(cx, |shell, window, cx| shell.tab(false, window, cx)));
    cx.on_action(|_: &NextPanel, cx| with_window(cx, |shell, window, cx| shell.step_panel(true, window, cx)));
    cx.on_action(|_: &RowMenu, cx| with_window(cx, |shell, window, cx| shell.row_menu(window, cx)));
    cx.on_action(|_: &PreviousPanel, cx| with_window(cx, |shell, window, cx| shell.step_panel(false, window, cx)));
    cx.on_action(|_: &ToggleList, cx| with_shell(cx, |shell, cx| shell.toggle_list(cx)));
    cx.on_action(|_: &Quit, cx| cx.quit());
    // What is open closes first: a sheet, a menu, a panel, then the tab below. The window last.
    cx.on_action(|_: &CloseWindow, cx| {
        with_shell(cx, |shell, cx| {
            if !shell.close_open(cx) {
                cx.quit()
            }
        })
    });
    cx.on_action(|_: &OpenProject, cx| with_shell(cx, |shell, cx| shell.choose_project(cx)));
    cx.on_action(|_: &NewTask, cx| with_window(cx, Shell::new_task));
    cx.on_action(|_: &SendOrApprove, cx| with_window(cx, Shell::send_or_approve));
    cx.on_action(|_: &NextNeed, cx| with_shell(cx, Shell::next_need));
    cx.on_action(|_: &Refresh, cx| with_shell(cx, Shell::refresh));
    cx.on_action(|_: &Find, cx| with_window(cx, Shell::find));
    cx.on_action(|_: &Minimize, cx| with_window(cx, |_, window, _| window.minimize_window()));
    cx.on_action(|_: &Zoom, cx| with_window(cx, |_, window, _| window.zoom_window()));
    cx.on_action(|_: &Shortcuts, cx| with_window(cx, |shell, window, cx| shell.open_sheet(ui::Sheet::Shortcuts, window, cx)));
    // A probe, screenshot or self-test must never start a real update session.
    if checks_available && let Some(updates) = updater::Updater::start() {
        cx.set_global(updates);
    }
    cx.on_action(|_: &AboutCoop, cx| with_window(cx, |shell, window, cx| shell.open_sheet(ui::Sheet::About, window, cx)));
    cx.on_action(|_: &Settings, cx| with_window(cx, |shell, window, cx| shell.open_sheet(ui::Sheet::Settings, window, cx)));
    cx.on_action(|_: &CheckForUpdates, cx| with_window(cx, Shell::check_updates));
    cx.on_action(|_: &Diagnostics, cx| with_shell(cx, Shell::open_diagnostics));
    cx.on_action(|_: &ShowLogs, cx| with_shell(cx, Shell::show_logs));
    cx.on_action(|_: &Documentation, cx| cx.open_url("https://coop.dryga.com/docs.html"));
    cx.on_action(|_: &ReportIssue, cx| cx.open_url("https://github.com/AndrewDryga/coop/issues/new"));
    cx.on_action(|_: &InstallCommand, cx| with_shell(cx, |shell, cx| shell.install_command(cx)));
    cx.on_action(|_: &RemoveCommand, cx| with_shell(cx, |shell, cx| shell.remove_command(cx)));
    cx.on_action(|_: &CopyDebugInfo, cx| with_shell(cx, |shell, cx| shell.copy_debug_info(cx)));
    cx.on_action(|_: &AskAgent, cx| with_shell(cx, |shell, cx| shell.ask_agent(cx)));
    cx.on_action(|_: &NextUnviewed, cx| {
        with_window(cx, |shell, window, cx| {
            // A button or the unfocused diff can have an empty key context.
            if !input::typing(window) {
                views::review::advance(shell, false, cx);
                // In a checkout the diff moves to another file. The keyboard outline must not stay
                // on the row that was clicked before: two rows would read as the current one.
                if shell.standalone_checkout().is_some() && !shell.keyboard_free(window, cx) {
                    window.focus(&shell.panel_handle(panels::Panel::Page).clone(), cx);
                }
            }
        })
    });
    cx.on_action(|_: &GoBack, cx| with_shell(cx, |shell, cx| shell.go_back(cx)));
    cx.on_action(|_: &GoForward, cx| with_shell(cx, |shell, cx| shell.go_forward(cx)));
    // The screenshot viewer's keys. They do nothing while it is closed.
    cx.on_action(|_: &Dismiss, cx| with_window(cx, |shell, window, cx| shell.escape_key(window, cx)));
    cx.on_action(|_: &ZoomIn, cx| with_shell(cx, |shell, cx| shell.lightbox_zoom(1.4, cx)));
    cx.on_action(|_: &ZoomOut, cx| with_shell(cx, |shell, cx| shell.lightbox_zoom(1.0 / 1.4, cx)));
    cx.on_action(|_: &ZoomFit, cx| with_shell(cx, |shell, cx| shell.lightbox_fit(cx)));
    // In the viewer Left and Right show the screenshot before or after; on a sidebar project
    // they fold and unfold its agents.
    cx.on_action(|_: &StepLeft, cx| {
        with_window(cx, |shell, window, cx| if shell.lightbox_box_step(-1.0, 0.0, false, cx) {} else if shell.lightbox.is_some() { shell.lightbox_step(false, -1, cx) } else { shell.fold_row(false, window, cx) })
    });
    cx.on_action(|_: &StepRight, cx| {
        with_window(cx, |shell, window, cx| if shell.lightbox_box_step(1.0, 0.0, false, cx) {} else if shell.lightbox.is_some() { shell.lightbox_step(false, 1, cx) } else { shell.fold_row(true, window, cx) })
    });
    cx.on_action(|_: &StepFirst, cx| with_window(cx, |shell, window, cx| shell.jump(isize::MIN, window, cx)));
    cx.on_action(|_: &StepLast, cx| with_window(cx, |shell, window, cx| shell.jump(isize::MAX, window, cx)));
    cx.on_action(|_: &StepPageUp, cx| with_window(cx, |shell, window, cx| shell.jump(-10, window, cx)));
    cx.on_action(|_: &StepPageDown, cx| with_window(cx, |shell, window, cx| shell.jump(10, window, cx)));
    cx.on_action(|_: &StepUp, cx| with_window(cx, |shell, window, cx| shell.arrow(-1, window, cx)));
    cx.on_action(|_: &StepDown, cx| with_window(cx, |shell, window, cx| shell.arrow(1, window, cx)));
    // Command-Up and Command-Down: the change before or after in the viewer, else the first or last row.
    cx.on_action(|_: &PreviousChange, cx| {
        with_window(cx, |shell, window, cx| if shell.lightbox.is_some() { shell.lightbox_change(-1, window, cx) } else { shell.jump(isize::MIN, window, cx) })
    });
    cx.on_action(|_: &NextChange, cx| {
        with_window(cx, |shell, window, cx| if shell.lightbox.is_some() { shell.lightbox_change(1, window, cx) } else { shell.jump(isize::MAX, window, cx) })
    });
    // Return goes on to the button or field that has the keyboard; with none, it opens the need
    // the arrows chose.
    // Space and Option with an arrow act on the row the arrows are on. A button of a row that
    // has the keyboard keeps its own Space, so the key always goes on.
    for run in [false, true] {
        let pick = move |cx: &mut App| {
            cx.propagate();
            with_window(cx, move |shell, window, cx| shell.pick_step(run, window, cx))
        };
        if run {
            cx.on_action(move |_: &PickRun, cx| pick(cx));
        } else {
            cx.on_action(move |_: &PickStep, cx| pick(cx));
        }
    }
    cx.on_action(|_: &MoveUp, cx| with_window(cx, |shell, window, cx| shell.move_step(-1, window, cx)));
    cx.on_action(|_: &MoveDown, cx| with_window(cx, |shell, window, cx| shell.move_step(1, window, cx)));
    cx.on_action(|_: &OpenStep, cx| {
        cx.propagate();
        with_window(cx, |shell, window, cx| shell.open_step(window, cx))
    });
    cx.on_action(|_: &QuickSwitch, cx| with_window(cx, |shell, window, cx| shell.toggle_switcher(window, cx)));
    for (action_by, by) in [(true, -1isize), (false, 1)] {
        let step = move |cx: &mut App| {
            with_shell(cx, move |shell, cx| {
                const PAGES: [Page; 8] = Page::ALL;
                if let Some(at) = PAGES.iter().position(|p| *p == shell.page).filter(|_| !shell.is_bare()) {
                    shell.go_by_key(PAGES[(at as isize + by).rem_euclid(8) as usize], cx)
                }
            })
        };
        if action_by {
            cx.on_action(move |_: &PreviousPage, cx| step(cx));
        } else {
            cx.on_action(move |_: &NextPage, cx| step(cx));
        }
    }
    cx.on_action(|_: &PreviousView, cx| with_shell(cx, |shell, cx| shell.task_view_step(-1, cx)));
    cx.on_action(|_: &NextView, cx| with_shell(cx, |shell, cx| shell.task_view_step(1, cx)));
    go_on::<GoOverview>(cx, Page::Overview);
    go_on::<GoNeeds>(cx, Page::Needs);
    go_on::<GoTasks>(cx, Page::Tasks);
    go_on::<GoReview>(cx, Page::Review);
    go_on::<GoNetwork>(cx, Page::Network);
    go_on::<GoBoxes>(cx, Page::Boxes);
    go_on::<GoAccounts>(cx, Page::Accounts);
    go_on::<GoLoadout>(cx, Page::Loadout);
    cx.bind_keys(window_keys());
    // After the window's own keys: a key both bind, such as an arrow, goes to the text field that has
    // focus, and to the window only when none has.
    input::bind_keys(cx);
    cx.set_menus([
        Menu::new("co:op").items([
            MenuItem::action("About co:op", AboutCoop),
            MenuItem::action("Settings…", Settings),
            MenuItem::action("Check for Updates…", CheckForUpdates),
            MenuItem::separator(),
            MenuItem::action("Install Command-Line Tool", InstallCommand),
            MenuItem::action("Remove Command-Line Tool", RemoveCommand),
            MenuItem::separator(),
            MenuItem::action("Quit co:op", Quit),
        ]),
        Menu::new("File").items([
            MenuItem::action("New Task", NewTask),
            MenuItem::action("Open Project…", OpenProject),
            MenuItem::separator(),
            MenuItem::action("Close", CloseWindow),
        ]),
        // The text actions, so the menu bar and VoiceOver list them; macOS sends each to the focused field.
        Menu::new("Edit").items([
            MenuItem::os_action("Undo", input::Undo, gpui::OsAction::Undo),
            MenuItem::os_action("Redo", input::Redo, gpui::OsAction::Redo),
            MenuItem::separator(),
            MenuItem::os_action("Cut", input::Cut, gpui::OsAction::Cut),
            MenuItem::os_action("Copy", input::Copy, gpui::OsAction::Copy),
            MenuItem::os_action("Paste", input::Paste, gpui::OsAction::Paste),
            MenuItem::os_action("Select All", input::SelectAll, gpui::OsAction::SelectAll),
            MenuItem::separator(),
            MenuItem::action("Find", Find),
        ]),
        Menu::new("View").items([
            MenuItem::action("Overview", GoOverview),
            MenuItem::action("Needs You", GoNeeds),
            MenuItem::action("Tasks", GoTasks),
            MenuItem::action("Review", GoReview),
            MenuItem::action("Loadout", GoLoadout),
            MenuItem::action("Network", GoNetwork),
            MenuItem::action("Boxes", GoBoxes),
            MenuItem::action("Accounts", GoAccounts),
            MenuItem::separator(),
            MenuItem::action("Super Agent", AskAgent),
            MenuItem::action("Go to…", QuickSwitch),
            MenuItem::action("Next Need", NextNeed),
            MenuItem::separator(),
            MenuItem::action("Next Panel", NextPanel),
            MenuItem::action("Previous Panel", PreviousPanel),
            MenuItem::separator(),
            MenuItem::action("Back", GoBack),
            MenuItem::action("Forward", GoForward),
            MenuItem::separator(),
            MenuItem::action("Refresh", Refresh),
        ]),
        Menu::new("Window").items([MenuItem::action("Minimize", Minimize), MenuItem::action("Zoom", Zoom)]),
        Menu::new("Help").items([
            MenuItem::action("Keyboard Shortcuts", Shortcuts),
            MenuItem::separator(),
            MenuItem::action("Diagnostics…", Diagnostics),
            MenuItem::action("Show Logs in Finder", ShowLogs),
            MenuItem::action("Copy Debug Info", CopyDebugInfo),
            MenuItem::separator(),
            MenuItem::action("Documentation", Documentation),
            MenuItem::action("Report an Issue…", ReportIssue),
        ]),
    ]);
}

const HELP: &str = "coop-gui: a window onto co:op

Usage: coop-gui [options] [<project path>...]

  With no paths, shows the projects co:op has run in lately.

OPTIONS
  --demo            start on simulated data
  --page <name>     overview, needs-you, tasks, review, loadout, network, boxes or
                    accounts
  --size <WxH>      window size, for example 1440x900
  --shot <file>     render one frame to a PNG and quit
  --shot-after <s>  seconds to wait before --shot (default 3)
  --open-task       with --shot: open the first blocked task's detail
  --scope <p[:a]>   start narrowed to a project, or to one agent in it named
                    as the rail names it, for example atlas-api:loop
  --selftest        run the simulated window tests (requires the shots feature)
  --check-bundle    say which coop, history reader and updater this app carries,
                    and exit 1 when one it should carry is missing
  --notify-test     post one test notification and quit
  --answer-test <a> with one project path: answer its first blocked task with
                    <a> through the window, for real, and report what coop said
  --land <what>     open the Review page on fork:<project>/<name>,
                    branch:<project> or commit:<project> (its newest commit
                    that closed a task); --tab summary, commits, checks,
                    files, activity or output
  --comment <r:t>   with --shot and --land: put comment <t> on diff row <r>;
                    repeat for more. --compose <r> opens the field on row <r>
  --box <name>      open the Boxes page with that container's log
  --hover-block     with --shot: point at a blocked attempt on the chart
  --land-test <f>   with one project path: merge its fork <f> through the
                    window, for real, and print what coop said
  --checks-test <f> with one project path: run the checks of its fork <f>
                    through the window, and print how the Checks tab reads them
  --comment-test <t> with one project path: comment <t> on its newest commit
                    that closed a task and send it, for real, as a task
  --push-test       with one project path: sign and push its branch through
                    the window, for real, and print what was printed

KEYS
  ctrl-1 to 8       Overview, Needs you, Tasks, Review, Loadout, Network, Boxes,
                    Accounts
  cmd-[ and cmd-]   back and forward
  cmd-j             ask the Super Agent
  cmd-,             settings
  cmd-shift-[ and ] the page before and the page after
  cmd-p             go to anything or run a command by typing
  cmd-shift-u       next file in a checkout, next unviewed file or comment in a review
  Tab, Shift-Tab    move keyboard focus
  cmd-w, cmd-q      close the window and quit
";

struct Args {
    mode: Mode,
    page: Page,
    size: (f32, f32),
    shot: Option<String>,
    shot_after: Duration,
    open_task: bool,
    scope: Option<String>,
    selftest: bool,
    notify_test: bool,
    answer_test: Option<String>,
    comment_test: Option<String>,
    push_test: bool,
    land: Option<String>,
    tab: Option<String>,
    land_test: Option<String>,
    checks_test: Option<String>,
    setup_test: Option<String>,
    open_box: Option<String>,
    hover_block: bool,
    /// For --shot: comments to place on diff rows, and the row whose comment field is open.
    comments: Vec<(usize, String)>,
    compose: Option<usize>,
    projects: Vec<String>,
}

fn window_size(text: &str) -> Option<(f32, f32)> {
    let (width, height) = text.split_once('x')?;
    let (w, h) = (width.parse::<u16>().ok()?, height.parse::<u16>().ok()?);
    (w > 0 && h > 0).then_some((w.into(), h.into()))
}

impl Args {
    fn live_probes(&self) -> usize {
        [
            self.answer_test.is_some(),
            self.comment_test.is_some(),
            self.land_test.is_some(),
            self.checks_test.is_some(),
            self.push_test,
            self.setup_test.is_some(),
        ]
        .into_iter()
        .filter(|enabled| *enabled)
        .count()
    }
}

fn args() -> Args {
    let mut a = Args {
        mode: Mode::Live,
        page: Page::Overview,
        size: (1440.0, 900.0),
        shot: None,
        shot_after: Duration::from_secs(3),
        open_task: false,
        scope: None,
        selftest: false,
        notify_test: false,
        answer_test: None,
        comment_test: None,
        push_test: false,
        land: None,
        setup_test: None,
        comments: Vec::new(),
        compose: None,
        tab: None,
        land_test: None,
        checks_test: None,
        open_box: None,
        hover_block: false,
        projects: Vec::new(),
    };
    let mut it = std::env::args().skip(1);
    while let Some(arg) = it.next() {
        match arg.as_str() {
            "-h" | "--help" => {
                print!("{HELP}");
                std::process::exit(0);
            }
            "--check-bundle" => std::process::exit(check_bundle()),
            "--demo" => a.mode = Mode::Demo,
            "--open-task" => a.open_task = true,
            "--scope" => match it.next() {
                Some(s) => a.scope = Some(s),
                None => fail("--scope takes a project, or project:agent"),
            },
            "--notify-test" => a.notify_test = true,
            "--land" => match it.next() {
                Some(spec) => {
                    a.land = Some(spec);
                    a.page = Page::Review;
                }
                None => fail("--land takes fork:<project>/<name>, branch:<project> or commit:<project>"),
            },
            "--box" => match it.next() {
                Some(name) => {
                    a.open_box = Some(name);
                    a.page = Page::Boxes;
                }
                None => fail("--box takes part of a container's name"),
            },
            "--hover-block" => a.hover_block = true,
            "--comment" => match it
                .next()
                .as_deref()
                .and_then(|s| s.split_once(':'))
                .and_then(|(row, text)| row.parse().ok().map(|row| (row, text.to_string())))
            {
                Some(comment) => a.comments.push(comment),
                None => fail("--comment takes <diff row>:<text>"),
            },
            "--compose" => match it.next().and_then(|row| row.parse().ok()) {
                Some(row) => a.compose = Some(row),
                None => fail("--compose takes a diff row"),
            },
            "--tab" => match it.next() {
                Some(tab) if matches!(tab.as_str(), "summary" | "commits" | "files" | "checks" | "activity" | "output") => {
                    a.tab = Some(tab)
                }
                _ => fail("--tab takes summary, commits, checks, files, activity or output"),
            },
            "--land-test" => match it.next() {
                Some(fork) => a.land_test = Some(fork),
                None => fail("--land-test takes a fork's name"),
            },
            "--setup-test" => match it.next() {
                Some(dir) => a.setup_test = Some(dir),
                None => fail("--setup-test takes a folder to set up"),
            },
            "--checks-test" => match it.next() {
                Some(fork) => a.checks_test = Some(fork),
                None => fail("--checks-test takes a fork's name"),
            },
            "--answer-test" => match it.next() {
                Some(text) => a.answer_test = Some(text),
                None => fail("--answer-test takes the answer to send"),
            },
            "--comment-test" => match it.next() {
                Some(text) => a.comment_test = Some(text),
                None => fail("--comment-test takes the comment to send"),
            },
            "--push-test" => a.push_test = true,
            "--selftest" => {
                if !cfg!(feature = "shots") {
                    fail("--selftest needs the shots feature. Run make desktop-test in the source checkout.");
                }
                // The views of the scratch repositories it reads go in its own folder, removed at its end.
                git::set_root(std::env::temp_dir().join(format!("coop-gui-brief-{}", std::process::id())).join("gitviews"));
                a.selftest = true;
                // The places only the self-test reads are noted from the first frame.
                controls::set_probing(true);
                a.mode = Mode::Demo;
                a.size = (1440.0, 900.0);
            }
            "--page" => match it.next().as_deref().and_then(Page::parse) {
                Some(p) => a.page = p,
                None => fail("--page takes overview, needs-you, tasks, review, loadout, network, boxes or accounts"),
            },
            "--size" => match it.next().and_then(|s| window_size(&s)) {
                Some(s) => a.size = s,
                None => fail("--size takes WxH, for example 1440x900"),
            },
            "--shot" => match it.next() {
                Some(p) => a.shot = Some(p),
                None => fail("--shot takes a file path"),
            },
            "--shot-after" => match it.next().and_then(|s| Duration::try_from_secs_f32(s.parse().ok()?).ok()) {
                Some(s) => a.shot_after = s,
                None => fail("--shot-after takes seconds"),
            },
            flag if flag.starts_with('-') => fail(&format!("unknown option {flag}")),
            path => a.projects.push(path.to_string()),
        }
    }
    refuse_unknown_steps();
    let probes = a.live_probes();
    // --setup-test takes its own folder. Never combine a writing probe with a demo or screenshot.
    if probes > 0
        && (probes != 1
            || a.projects.len() != usize::from(a.setup_test.is_none())
            || a.mode == Mode::Demo
            || a.notify_test
            || a.shot.is_some())
    {
        fail("Run one live test with exactly one disposable project folder");
    }
    if a.mode == Mode::Live {
        a.projects = live::project_paths(&a.projects).unwrap_or_else(|e| fail(&e));
    }
    a
}

/// Every step name `COOP_GUI_TASKS` knows, each written `name` or `name=<value>`: the setup of the
/// page, then the steps run in order and the waits before the shot.
/// `every_step_the_code_reads_is_known` holds this list to the code that reads the steps.
const TASK_STEPS: &[&str] = &[
    "group", "plan", "screens", "seen", "seen-half", "visit-seen", "screen", "send-note", "close-viewer",
    "show-seen", "pick-screens", "feed-scroll", "rail-scroll", "accounts-scroll", "days", "done", "stacked", "down", "pan", "rows", "unfold",
    "zoom", "backlog", "release", "releases", "picker", "consoles", "consoles-failed", "work", "work-list", "uncommitted", "console", "discard",
    "merge", "said-files", "dock", "start", "agent", "pick", "stack", "thread", "queue", "queue-stop", "queue-edit", "queue-now",
    "chat", "guide", "diagnostics", "users", "boxes-open", "record", "viewed", "fold", "span", "review", "problem",
    "no-checks", "offline", "unread", "disk", "stalled", "quiet", "conflict", "changed", "checkout", "checkout-failed",
    "actions-jobs", "merged", "merge-dirty", "host", "ask-fork", "empty", "no-needs", "builds", "fresh", "labels", "bare",
    "labels-menu", "needs", "projects", "switch", "review-search", "long-project", "big-commits",
    "project-menu", "queue-menu", "missing", "worktree-wait", "long-queues", "fork-queue", "net-loading",
    "unread-destination", "service-rules", "approval", "blocked", "approval-files", "approval-wait", "approval-saving",
    "approval-personal", "approval-refused", "approval-unread", "approval-range", "approval-rules", "box-pending", "box-building", "box-review", "box-history", "box-approval", "unapproved", "signing", "host-files", "approval-host-files",
    "approval-mcp", "approval-skills", "approval-worker", "approval-local", "approval-session", "approval-setup", "approval-all", "approval-roles", "approval-accounts", "approval-folders", "approval-fork", "approval-ssh", "approval-ssh-keys", "services", "services-files",
    "services-started", "serve", "serve-restart", "serve-started", "serve-uses", "serve-downloading",
    "preview", "preview-starting", "preview-running", "preview-failed", "services-refused", "services-in",
    "approval-terminal", "stuck", "new", "opening", "opening-late", "open", "task-page", "folder", "attach",
    "tag", "run-as", "search", "title", "context", "described", "details", "subtask", "typing", "create",
    "idea", "investigate", "create-menu", "hide", "discard-form", "discard-draft", "activity", "lightbox",
    "update", "warn", "say", "note", "shots", "compare", "swipe", "run-menu", "change", "files",
    "fork-shots", "answer", "answer-send", "same-question", "net-off", "answer-sending", "answer-refused", "label",
    "pull", "fetch", "hover", "wheel", "type", "file-over", "drafting", "updates", "key", "click",
    "log", "right-click", "cmd-click", "shift-click", "wait", "then-as", "then-say", "then-wait", "grow", "all-agent", "all-say", "all-wait", "all-handoff", "all-wait2", "all-remember", "all-queue", "all-draft", "all-show", "voice",
];

/// Every name `COOP_GUI_DO` knows, written `name` or `name:<value>`.
const DO_STEPS: &[&str] = &["document", "login", "loadout", "box-settings", "edit-checks", "fork-checks", "secrets", "secrets-none", "secret-form", "secret-add", "rework", "discard", "autoreview", "pr-preview", "pr", "fork-edits", "pull", "pulling", "end", "push", "push-refused", "push-auth", "new-branch", "resume", "settings", "visit"];

/// The first step in `list` whose name `known` lacks: steps are split at `split` when given,
/// and a name ends at `ends`. Only the name is returned, never the value after it.
fn unknown_step<'a>(list: &'a str, split: Option<char>, ends: char, known: &[&str]) -> Option<&'a str> {
    let steps: Vec<&str> = match split {
        Some(c) => list.split(c).collect(),
        None => vec![list],
    };
    steps.into_iter().map(|step| step.split_once(ends).map_or(step, |(name, _)| name)).find(|name| !name.is_empty() && !known.contains(name))
}

/// A misspelled step would be skipped without a word and the picture taken without it, so the
/// run stops before any window opens.
fn refuse_unknown_steps() {
    for (var, split, ends, known) in [("COOP_GUI_TASKS", Some(','), '=', TASK_STEPS), ("COOP_GUI_DO", None, ':', DO_STEPS)] {
        if let Some(name) = std::env::var(var).ok().and_then(|list| unknown_step(&list, split, ends, known).map(String::from)) {
            eprintln!("coop-gui: {var} has no step named {name:?}");
            std::process::exit(2);
        }
    }
}

fn fail(msg: &str) -> ! {
    eprintln!("coop-gui: {msg}\n\n{HELP}");
    std::process::exit(2);
}

fn reduce_motion() -> bool {
    use objc2::{class, msg_send, rc::Retained, runtime::AnyObject};

    // SAFETY: Called on the AppKit thread. NSWorkspace's shared instance exposes
    // this BOOL property on every supported macOS version.
    unsafe {
        let workspace: Retained<AnyObject> = msg_send![class!(NSWorkspace), sharedWorkspace];
        msg_send![&*workspace, accessibilityDisplayShouldReduceMotion]
    }
}

fn main() {
    live::replaced_on_disk(); // notes the program this process started from
    // `--approve-probe <dir> <y|n|wait-y|wait-n>` checks the approval session against a real coop, with no window.
    let probe: Vec<String> = std::env::args().collect();
    // One SVG rendered for the window that started this process: see `svg_picture`.
    if probe.get(1).map(String::as_str) == Some(svg_picture::FLAG) {
        std::process::exit(svg_picture::child());
    }
    if probe.get(1).map(String::as_str) == Some("--approve-probe") {
        std::process::exit(approve::probe(
            probe.get(2).map(String::as_str).unwrap_or("."),
            probe.get(3).map(String::as_str).unwrap_or("n"),
        ));
    }
    // `--start-probe <dir> <y,n,...>` checks the structured service review against a real coop up, with no window.
    if probe.get(1).map(String::as_str) == Some("--start-probe") {
        std::process::exit(start::probe(probe.get(2).map(String::as_str).unwrap_or("."), probe.get(3).map(String::as_str).unwrap_or("")));
    }
    // `--acp-probe <dir> <coop args...>` opens an agent session in a folder and closes it, with
    // no window and no message, so no model is called. It proves the agent starts and answers.
    // COOP_GUI_PROBE_SAY gives it one message to send, which does call the model.
    // `--thread-probe <dir> <file> <message>...` holds a conversation in a folder with no
    // window: each message is sent, and the agent is ended and started again between them, so
    // the second answer shows whether the session reopened.
    // `--force-close-probe <dir> <id>` closes a task as it stands, as the window's "Close anyway"
    // does on its confirming press, with no window. For a scratch repo only.
    if probe.get(1).map(String::as_str) == Some("--force-close-probe") {
        let (dir, id) = (probe.get(2).cloned().unwrap_or_default(), probe.get(3).cloned().unwrap_or_default());
        if let Err(err) = ui::fill_state_template(&dir, &id) {
            fail(&err.to_string());
        }
        let argv = ui::force_close_argv(&id);
        let out = std::process::Command::new(&argv[0])
            .args(&argv[1..])
            .current_dir(&dir)
            .env("NO_COLOR", "1")
            .stdin(std::process::Stdio::null())
            .output()
            .expect("run");
        println!("{}", model::command_failure(&out.stdout, &out.stderr).unwrap_or_default());
        std::process::exit(out.status.code().unwrap_or(1));
    }
    if probe.get(1).map(String::as_str) == Some("--thread-probe") {
        let (dir, file) = (probe.get(2).cloned().unwrap_or_default(), probe.get(3).cloned().unwrap_or_default());
        // COOP_GUI_PROBE_SWITCH names another agent: it takes the conversation over from the
        // second message on, as a change in the window's agent picker does.
        let switch = std::env::var("COOP_GUI_PROBE_SWITCH").ok();
        for (n, said) in probe.iter().skip(4).enumerate() {
            let thread = acp::Thread::open(acp::Spec {
                dir: dir.clone(),
                argv: vec!["coop".into(), "acp".into()],
                brief: std::env::var("COOP_GUI_PROBE_BRIEF").unwrap_or_else(|_| "Answer in one short sentence.".into()),
                file: file.clone(),
                project_agent: false,
            });
            // COOP_GUI_PROBE_REOPEN names another agent too, but as a restart of the window finds
            // it: the saved conversation is opened with the new agent already named.
            let thread = match std::env::var("COOP_GUI_PROBE_REOPEN").ok().filter(|_| n == 1) {
                Some(to) => {
                    let mut spec = thread.spec.clone();
                    spec.argv.push(to);
                    acp::Thread::open(spec)
                }
                None => thread,
            };
            let thread = match switch.as_ref().filter(|_| n == 1) {
                Some(to) => {
                    let mut spec = thread.spec.clone();
                    spec.argv.push(to.clone());
                    acp::Thread::hand_over(&thread, spec, to)
                }
                None => thread,
            };
            thread.send(said.clone());
            while thread.busy() {
                std::thread::sleep(Duration::from_millis(200));
            }
            for item in thread.items().iter() {
                match item {
                    acp::Item::You(t) => println!("you: {t}"),
                    acp::Item::Agent(t) => println!("agent: {t}"),
                    acp::Item::Tool(t) => println!("tool: {t}"),
                    acp::Item::Note(t) => println!("note: {t}"),
                    acp::Item::Coop(t) => println!("coop: {t}"),
                }
            }
            if let acp::State::Failed(why) = thread.state() {
                println!("failed: {why}");
                std::process::exit(1);
            }
            thread.close();
            println!("--");
            std::thread::sleep(Duration::from_secs(8));
        }
        std::process::exit(0);
    }
    if probe.get(1).map(String::as_str) == Some("--acp-probe") {
        let dir = probe.get(2).cloned().unwrap_or_else(|| ".".into());
        let argv: Vec<String> = std::iter::once("coop".to_string()).chain(probe.iter().skip(3).cloned()).collect();
        let chat = acp::send(dir.clone(), argv, dir, std::env::var("COOP_GUI_PROBE_SAY").unwrap_or_default(), || {});
        while chat.running() {
            std::thread::sleep(Duration::from_millis(200));
        }
        for line in chat.lines.lock().unwrap_or_else(|e| e.into_inner()).iter() {
            println!("{line}");
        }
        std::process::exit(match chat.stage() {
            acp::Stage::Done => 0,
            acp::Stage::Failed(why) => {
                println!("failed: {why}");
                1
            }
            _ => 2,
        });
    }
    // Select one runtime for the lifetime of the desktop and all its child processes.
    if let Some(runtime) = ui::Preferences::startup().runtime.command() {
        // SAFETY: the app is single-threaded here, before AppKit, GPUI and live readers start.
        unsafe { std::env::set_var("COOP_RUNTIME", runtime); }
    }
    let args = args();
    let live = Arc::new(Shared::default());
    let demo = Arc::new(Shared::default());
    match args.mode {
        Mode::Demo => {
            diagnostics::simulate();
            demo::spawn_once(demo.clone());
        }
        Mode::Live => {
            // Readers can load saved projects while AppKit prepares the first window.
            live.active.store(true, std::sync::atomic::Ordering::Relaxed);
            live::spawn(live.clone(), args.projects.clone());
            housekeeping::daily();
        }
    }

    application().with_assets(theme::Assets).run(move |cx: &mut App| {
        cx.set_reduce_motion(reduce_motion());
        if let Err(err) = cx.text_system().add_fonts(theme::fonts()) {
            eprintln!("coop-gui: could not load the bundled fonts: {err:#}");
        }
        #[cfg(feature = "shots")]
        if let Some(path) = args.shot.clone().filter(|_| std::env::var_os("COOP_GUI_ICONS").is_some()) {
            return icon_sheet::shoot(cx, path, args.size);
        }
        // A start with no arguments is a person opening the app: it shows what it showed last,
        // where it was on screen.
        let remember = std::env::args().len() == 1;
        let last: Vec<f32> = if remember { std::fs::read_to_string(live::state_file()).unwrap_or_default().lines().find_map(|l| l.strip_prefix("window=").map(|w| w.split(',').filter_map(|n| n.parse().ok()).collect())).unwrap_or_default() } else { Vec::new() };
        let bounds = match last[..] {
            [x, y, w, h] if last.iter().all(|n| n.is_finite()) && w >= 1180.0 && h >= 720.0 => Bounds::new(point(px(x), px(y)), size(px(w), px(h))),
            _ => Bounds::centered(None, size(px(args.size.0), px(args.size.1)), cx),
        };
        let visible = args.shot.is_none() && !args.selftest && args.live_probes() == 0;
        HIDDEN_WINDOW.store(!visible, std::sync::atomic::Ordering::Relaxed);
        let options = WindowOptions {
            window_bounds: Some(WindowBounds::Windowed(bounds)),
            titlebar: Some(TitlebarOptions { title: Some("co:op".into()), appears_transparent: true, traffic_light_position: Some(point(px(18.), px(18.))) }),
            window_min_size: Some(size(px(1180.), px(720.))),
            show: visible,
            focus: visible && (fps_report().is_none() || std::env::var_os("COOP_GUI_FPS_FRONT").is_some()),
            ..Default::default()
        };
        let (mode, page, shot, shot_after, open_task, selftest, scope, notify_test, answer_test) = (args.mode, args.page, args.shot.clone(), args.shot_after, args.open_task, args.selftest, args.scope.clone(), args.notify_test, args.answer_test.clone());
        let (land, tab, land_test, open_box, hover_block) = (args.land.clone(), args.tab.clone(), args.land_test.clone(), args.open_box.clone(), args.hover_block);
        let checks_test = args.checks_test.clone();
        let setup_test = args.setup_test.clone();
        let (comments, compose, comment_test, push_test) = (args.comments.clone(), args.compose, args.comment_test.clone(), args.push_test);
        let checks_available = mode == Mode::Live && options.show && !notify_test;
        let window = cx.open_window(options, move |window, cx| cx.new(|cx| {
            cx.observe_window_activation(window, |shell: &mut Shell, window, cx| {
                shell.window_active(window.is_window_active(), cx);
                if window.is_window_active() {
                    cx.set_reduce_motion(reduce_motion());
                    shell.refresh_linked_pr(Duration::from_secs(5), cx);
                } else {
                    views::overview::keep_presence(shell, std::time::SystemTime::now(), true);
                }
            })
            .detach();
            // A key press counts as input, whatever has the keyboard; the pointer's input is seen in
            // the Shell's frame.
            let me = cx.entity().downgrade();
            controls::watch_keys(cx).detach();
            cx.intercept_keystrokes(move |_, _, cx| {
                let _ = me.update(cx, |shell, _| views::overview::input_seen(shell, std::time::SystemTime::now()));
            })
            .detach();
            // Any key while Control is held closes the held guide and goes on as it would have.
            let me = cx.entity().downgrade();
            cx.intercept_keystrokes(move |_, _, cx| {
                let _ = me.update(cx, |shell, cx| shell.guide_close(cx));
            })
            .detach();
            // The viewer's keys that are no action: see `Shell::viewer_key`.
            let me = cx.entity().downgrade();
            cx.intercept_keystrokes(move |e, window, cx| {
                if me.update(cx, |shell, cx| shell.viewer_key(&e.keystroke, window, cx)).unwrap_or(false) {
                    cx.stop_propagation();
                }
            })
            .detach();
            let mut shell = Shell::new(live, demo, mode, page, cx);
            views::overview::load_presence(&mut shell);
            shell
        }));
        cx.on_window_closed(|cx, _| cx.quit()).detach();
        menus_and_keys(cx, checks_available);
        // The name macOS shows on a notification from this app.
        cx.set_app_identity("com.dryga.coop.gui", "co:op");
        cx.spawn(async move |cx| {
            let window = match window.await {
                Ok(w) => w,
                Err(err) => {
                    eprintln!("coop-gui: could not open a window: {err:#}");
                    cx.update(|cx| cx.quit());
                    return;
                }
            };
            cx.update(|cx| cx.set_global(Main(window)));
            // The held guide asks the window for its modifiers: see `Shell::guide_poll`. Often
            // while Control is down, seldom otherwise, and rarely behind another app.
            if shot.is_none() {
                cx.spawn(async move |cx| {
                    loop {
                        let Ok(wait) = window.update(cx, |shell, window, cx| {
                            shell.guide_poll(window, cx);
                            shell.voice_key_poll(window, cx);
                            if !window.is_window_active() {
                                500
                            } else if shell.guide.waits() || shell.guide.up() || shell.voice_key.waits() {
                                30
                            } else {
                                120
                            }
                        }) else {
                            break;
                        };
                        cx.background_executor().timer(Duration::from_millis(wait)).await;
                    }
                })
                .detach();
            }
            if shot.is_some() {
                // A screenshot run shows the person's marks but never adds to them.
                let _ = window.update(cx, |shell, _, _| shell.save_seen = false);
            }
            if remember {
                let _ = window.update(cx, |shell, _, cx| shell.restore_last(cx));
            }
            if notify_test {
                cx.update(|cx| cx.show_system_notification(gpui::SystemNotification { tag: "coop-gui-test".into(), title: "co:op can notify you".into(), body: "This is the test notification. A real one names what is waiting for you.".into(), actions: Vec::new() }));
                cx.background_executor().timer(Duration::from_secs(3)).await;
                cx.update(|cx| cx.quit());
                return;
            }
            if let Some(dir) = setup_test {
                let ok = probes::setup_for_real(window, dir, cx).await;
                cx.update(|cx| cx.quit());
                std::process::exit(if ok { 0 } else { 1 });
            }
            if let Some(fork) = checks_test {
                let ok = probes::land_for_real(window, fork, model::OpKind::Checks, cx).await;
                cx.update(|cx| cx.quit());
                std::process::exit(if ok { 0 } else { 1 });
            }
            if let Some(fork) = land_test {
                let ok = probes::land_for_real(window, fork, model::OpKind::Merge, cx).await;
                cx.update(|cx| cx.quit());
                std::process::exit(if ok { 0 } else { 1 });
            }
            if let Some(answer) = answer_test {
                // "@work-here" has the first todo task's agent do the task in the project folder.
                let ok = if answer == "@work-here" { probes::work_for_real(window, cx).await } else { probes::answer_for_real(window, answer, cx).await };
                cx.update(|cx| cx.quit());
                std::process::exit(if ok { 0 } else { 1 });
            }
            if let Some(text) = comment_test {
                let ok = probes::comment_for_real(window, text, cx).await;
                cx.update(|cx| cx.quit());
                std::process::exit(if ok { 0 } else { 1 });
            }
            if push_test {
                let ok = probes::push_for_real(window, cx).await;
                cx.update(|cx| cx.quit());
                std::process::exit(if ok { 0 } else { 1 });
            }
            if selftest {
                let ok = selftest::run(window, cx).await;
                cx.update(|cx| cx.quit());
                std::process::exit(if ok { 0 } else { 1 });
            }
            if page == Page::Review {
                cx.background_executor().timer(Duration::from_millis(if mode == Mode::Demo { 600 } else { 9000 })).await;
                let _ = window.update(cx, |shell, _, cx| {
                    // Choose the default landing in the requested project.
                    if let Some(scope) = &scope {
                        shell.scope_by_name(scope, cx);
                    }
                    match land.as_deref().and_then(|spec| spec.split_once(':')) {
                        Some(("fork", rest)) => {
                            if let Some((project, name)) = rest.split_once('/') {
                                shell.open_fork(project, name, cx);
                            }
                        }
                        Some(("branch", project)) => shell.open_branch(project, cx),
                        Some(("commit", spec)) => {
                            // "<project>/<text>": its newest commit whose subject holds the text.
                            let (project, part) = spec.split_once('/').unwrap_or((spec, ""));
                            let sha = shell.shared().world.lock().ok().and_then(|w| {
                                let mut all = w.shipped.iter().chain(&w.history);
                                all.find(|c| c.project == project && c.subject.contains(part)).map(|c| c.sha.clone())
                            });
                            match sha {
                                Some(sha) => shell.open_commit(project, &sha, cx),
                                None => shell.go(Page::Review, cx),
                            }
                        }
                        _ => shell.go(Page::Review, cx),
                    }
                    shell.tab = match tab.as_deref() {
                        Some("files") => ui::Tab::Files,
                        Some("commits") => ui::Tab::Commits,
                        Some("checks") => ui::Tab::Checks,
                        Some("activity") => ui::Tab::Activity,
                        Some("output") => ui::Tab::Output,
                        _ => shell.tab,
                    };
                });
            }
            // COOP_GUI_DO presses one thing on the fork or commit that --land opened, for a check
            // against a real project: "rework:<note>" requests changes with that note, "discard"
            // confirms and discards the fork, "autoreview" starts the automatic review, "pull"
            // fetches and rebases, "push" pushes every branch on simulated data, "end" scrolls the
            // list to its end, "settings" opens the Settings sheet.
            if let Ok(what) = std::env::var("COOP_GUI_DO") {
                cx.background_executor().timer(Duration::from_millis(if mode == Mode::Demo { 600 } else { 6000 })).await;
                let _ = window.update(cx, |shell, window, cx| match what.split_once(':').unwrap_or((what.as_str(), "")) {
                    ("rework", note) => {
                        shell.review_note.update(cx, |input, cx| input.set_text(note, cx));
                        shell.rework_review(cx);
                    }
                    ("discard", _) => {
                        if let Some(ui::Landing::Fork { project, name }) = shell.landing.clone() {
                            shell.confirm_discard = true;
                            shell.discard_fork(&project, &name, cx);
                        }
                    }
                    ("autoreview", _) => shell.first_read(cx),
                    // The project's settings forms: beside Boxes, beside Review, and in a fork's Checks tab.
                    ("box-settings", project) => shell.open_settings_form(project, views::project_settings::Place::Box, cx),
                    ("edit-checks", project) => shell.open_settings_form(project, views::project_settings::Place::Checks, cx),
                    ("fork-checks", at) => {
                        let (project, fork) = at.split_once('/').unwrap_or((at, ""));
                        shell.open_settings_form(project, views::project_settings::Place::Fork(fork.to_string()), cx);
                    }
                    // "secrets:<project>": the project lists secrets (demo only); "secret-form:<project>"
                    // also opens the save form of the one an agent asks for.
                    // "secret-add:<project>": the Secrets panel with the form that lists a new one.
                    ("secret-add", project) if mode == Mode::Demo => {
                        shell.shared().update(|w| demo::secrets(w, project));
                        shell.page = ui::Page::Loadout;
                        shell.loadout.tab = Some(views::loadout::Kind::Secrets);
                        shell.set_scope(Some(project.to_string()), None, cx);
                        let url = cx.new(|cx| crate::input::TextInput::new("https://api.github.com/repos/acme/app/**", cx));
                        url.update(cx, |i, cx| i.set_text("https://api.github.com/repos/acme/app/**", cx));
                        let more = cx.new(|cx| crate::input::TextInput::new("https://api.github.com/repos/acme/app/**", cx));
                        let mut add = views::secrets::SecretAdd::default();
                        (add.projects, add.rows, add.focus) = (vec![project.to_string()], vec![("GET", url), ("POST", more)], Some(cx.focus_handle()));
                        shell.secret_add = Some(add);
                        shell.secret_name.update(cx, |i, cx| i.set_text("GH_TOKEN", cx));
                    }
                    // "login:<agent|openrouter|server>": the sign-in form beside the Accounts page.
                    // "login:tab": the console tab of an agent's own sign-in.
                    ("login", "tab") if mode == Mode::Demo => drop(shell.sign_in_console("grok@work", "/tmp", cx)),
                    ("login", what) if mode == Mode::Demo => {
                        let kind = match what {
                            "openrouter" => views::accounts::LoginKind::OpenRouter,
                            "server" => views::accounts::LoginKind::Server,
                            agent => views::accounts::LoginKind::Agent(agent.to_string()),
                        };
                        shell.open_login(kind, None, cx);
                    }
                    // "loadout:<what>": the Loadout page with servers and secrets (demo only). <what> is
                    // "all", "mcp", "ssh", "secrets", "one" (one project), "mcp-form", "mcp-new", "ssh-form",
                    // "ssh-new", "skills", "skills-one", "skill-form", "skill-edit", "skill-own", "skill-new", "skill-import",
                    // "presets" (the table) or "presets-<row, lead, new, model, effort, agent, can or empty>".
                    ("loadout", what) if mode == Mode::Demo => {
                        shell.shared().update(|w| {
                            demo::secrets(w, "atlas-api");
                            demo::loadout(w, "atlas-api");
                        });
                        shell.page = ui::Page::Loadout;
                        shell.loadout_step(what, cx);
                        if let Some(how) = what.strip_prefix("presets") {
                            shell.stage_presets(how.trim_start_matches('-'), window, cx);
                        }
                    }
                    // "secrets-none:<project>": the secrets of a project that lists none.
                    ("secrets-none", project) if mode == Mode::Demo => {
                        shell.page = ui::Page::Loadout;
                        shell.loadout.tab = Some(views::loadout::Kind::Secrets);
                        shell.set_scope(Some(project.to_string()), None, cx);
                    }
                    ("secrets", project) | ("secret-form", project) if mode == Mode::Demo => {
                        shell.shared().update(|w| demo::secrets(w, project));
                        shell.page = ui::Page::Loadout;
                        shell.loadout.tab = Some(views::loadout::Kind::Secrets);
                        // The list is of every project, so a name's several values show; the form
                        // is opened from the project, on the value it shares with another.
                        if what.starts_with("secret-form") {
                            shell.set_scope(Some(project.to_string()), None, cx);
                            shell.open_secret(project, "GH_TOKEN", cx);
                        }
                    }
                    // The open fork's pull request panel while its preview is prepared.
                    ("pr-preview", _) => shell.stage_pr_preview(cx),
                    // "pr:<state>": the open fork's pull request in that state, built in memory (demo only).
                    ("pr", state) => shell.stage_pr(state, cx),
                    ("fork-edits", _) => shell.show_fork_edits(true, cx),
                    // Update from the remote, as Shipped's header presses it. It pulls for real in every
                    // project in view, so give it scratch projects.
                    ("pull", _) => shell.fetch_and_rebase(cx),
                    // "pulling:<project>": that project as an Update from the remote holds it, until the
                    // window closes (demo only): its branch's actions wait and say why.
                    ("pulling", project) if mode == Mode::Demo && !project.is_empty() => {
                        shell.pulling.push(project.to_string());
                        cx.notify();
                    }
                    // The Review list scrolled to its end, where older commits are read next.
                    ("end", _) => {
                        shell.scroll("landing").handle.scroll_to_bottom();
                        cx.notify();
                    }
                    // Push all, or "push:<project>" that one branch (signing first when it has unsigned
                    // commits), on simulated data only: it would push for real.
                    ("push", one) if mode == Mode::Demo && !one.is_empty() => shell.ask_push(vec![one.to_string()], false, cx),
                    ("push", _) if mode == Mode::Demo => {
                        let projects: Vec<String> = shell
                            .shared()
                            .world
                            .lock()
                            .map(|w| {
                                let ahead = |p: &&model::Project| p.branch.as_ref().is_some_and(|b| !b.upstream.is_empty() && !b.ahead.is_empty());
                                w.projects.iter().filter(ahead).map(|p| p.name.clone()).collect()
                            })
                            .unwrap_or_default();
                        shell.ask_push(projects, true, cx);
                    }
                    // "push-refused:<project>": that branch's push as the remote refuses it (demo only).
                    ("push-refused", project) => shell.stage_push_failed(project, false, cx),
                    // "push-auth:<project>": that branch's push as Git needs a password it cannot ask for.
                    ("push-auth", project) => shell.stage_push_failed(project, true, cx),
                    // "new-branch:<project>:submodule": that branch was just published from a submodule.
                    ("new-branch", rest) if mode == Mode::Demo && rest.ends_with(":submodule") => {
                        shell.stage_published_submodule(rest.trim_end_matches(":submodule"), cx);
                    }
                    // "new-branch:<project>[:none|several|local]": that branch follows no remote branch yet,
                    // with one origin, no remote, several without origin, or a folder as its remote.
                    ("new-branch", rest) if mode == Mode::Demo => {
                        let (project, how) = rest.split_once(':').unwrap_or((rest, ""));
                        shell.demo.update(|w| demo::new_branch(w, project, how));
                        cx.notify();
                    }
                    // A setup the last window was closed on, as the next window opens it again.
                    ("resume", dir) => shell.resume_setup(dir.to_string(), cx),
                    // The Settings sheet; "settings:configuration" or "settings:reader" with that runtime
                    // problem, "settings:changed" with another runtime chosen than the one running.
                    ("document", path) if mode == Mode::Demo => shell.read_document(path, cx),
                    ("settings", how) => shell.stage_settings(how, window, cx),
                    // The sample project as the welcome page opens it, with its way back.
                    ("visit", _) => {
                        shell.visiting_demo = true;
                        cx.notify();
                    }
                    _ => {}
                });
            }
            if !comments.is_empty() || compose.is_some() || std::env::var_os("COOP_GUI_FIRST_READ").is_some() {
                // The diff has to be read before a comment can name its line.
                cx.background_executor().timer(Duration::from_millis(if mode == Mode::Demo { 300 } else { 4000 })).await;
                let _ = window.update(cx, |shell, _, cx| {
                    for (row, text) in comments {
                        shell.composing = Some(row);
                        shell.comment_input.update(cx, |input, cx| input.set_text(&text, cx));
                        shell.add_comment(cx);
                    }
                    // COOP_GUI_FIRST_READ asks for a first read, so the picture shows its findings;
                    // "running" shows one still under way, "nothing" one that found nothing and
                    // "failed" one whose agent stopped before it answered.
                    match std::env::var("COOP_GUI_FIRST_READ").as_deref() {
                        Ok(stage @ ("running" | "nothing" | "failed")) => {
                            if let Some(landing) = shell.landing.clone() {
                                match stage {
                                    "running" => {
                                        shell.first_reads.insert(landing, 0);
                                    }
                                    "nothing" => {
                                        shell.auto_reviews.insert(landing, ui::AutoReview::Nothing);
                                    }
                                    _ => {
                                        shell.auto_reviews.insert(landing, ui::AutoReview::failed("The agent's session ended\nbefore it answered."));
                                    }
                                }
                            }
                        }
                        // "outdated": the first finding's file changed after it was found.
                        Ok(stage) => {
                            shell.first_read(cx);
                            if stage == "outdated"
                                && let Some(landing) = shell.landing.clone()
                                && let Some(c) = shell.comments.get_mut(&landing).map(std::sync::Arc::make_mut).and_then(|l| l.iter_mut().find(|c| c.suggested))
                            {
                                c.outdated = true;
                            }
                        }
                        Err(_) => {}
                    }
                    // COOP_GUI_REVIEW_SEND sends them, so the picture shows the agent's answers.
                    // "menu" only opens the send menu, so the picture shows where the comments can go.
                    if std::env::var("COOP_GUI_REVIEW_SEND").as_deref() == Ok("menu") {
                        shell.run_menu = Some("review");
                    } else if let Ok(then) = std::env::var("COOP_GUI_REVIEW_SEND") {
                        shell.send_review(cx);
                        // "talk" shows the conversation; "reply" leaves a reply waiting and opens the send menu.
                        shell.tab = if then == "talk" { ui::Tab::Activity } else { ui::Tab::Files };
                        if then == "reply" {
                            shell.take_answers_now();
                            shell.replying = Some(0);
                            shell.comment_input.update(cx, |input, cx| input.set_text("thank you", cx));
                            shell.add_reply(cx);
                            shell.run_menu = Some("review");
                        }
                    }
                    shell.composing = compose;
                    cx.notify();
                });
            }
            if let Some(part) = open_box {
                cx.background_executor().timer(Duration::from_millis(if mode == Mode::Demo { 600 } else { 9000 })).await;
                let _ = window.update(cx, |shell, _, cx| {
                    let found = shell.shared().world.lock().ok().and_then(|w| w.boxes.iter().find(|b| b.container.contains(&part)).map(|b| (b.container.clone(), b.role.clone(), b.runtime_cli.clone())));
                    if let Some((container, role, cli)) = found {
                        shell.open_log(&container, &role, &cli, cx);
                    }
                });
            }
            if let Some(scope) = scope.filter(|_| page != Page::Review) {
                // The agents are known once the first data has arrived.
                cx.background_executor().timer(Duration::from_millis(if mode == Mode::Demo { 600 } else { 6000 })).await;
                let _ = window.update(cx, |shell, _, cx| shell.scope_by_name(&scope, cx));
            }
            let Some(path) = shot else {
                // COOP_GUI_FPS=<seconds>: the window opens behind the others, prints how many times
                // it built its page in each second, then quits. An idle window builds none.
                if let Some(secs) = fps_report() {
                    std::thread::spawn(move || {
                        use std::sync::atomic::Ordering::Relaxed;
                        let mut last = ui::RENDERED.1.load(Relaxed);
                        for _ in 0..secs {
                            std::thread::sleep(Duration::from_secs(1));
                            let now = ui::RENDERED.1.load(Relaxed);
                            println!("fps: {}", now - last);
                            last = now;
                        }
                        std::process::exit(0);
                    });
                    if std::env::var_os("COOP_GUI_FPS_FRONT").is_some() {
                        cx.update(|cx| cx.activate(true));
                    }
                    return;
                }
                cx.update(|cx| cx.activate(true));
                return;
            };
            cx.background_executor().timer(shot_after).await;
            if open_task {
                let _ = window.update(cx, |shell, _, cx| shell.open_first_blocked(cx));
                cx.background_executor().timer(Duration::from_millis(400)).await;
            }
            // COOP_GUI_SETUP shows one stage of a first launch: welcome, first, stopped, connect, review, look, prepare, ready or add.
            #[cfg(feature = "shots")]
            if let Ok(stage) = std::env::var("COOP_GUI_SETUP") {
                // "look" is the review stage reached by pressing Review the files.
                let fixture = match stage.as_str() {
                    "look" => "review",
                    "instructions-look" => "instructions",
                    other => other,
                };
                let _ = window.update(cx, |shell, _, cx| shell.stage_setup(fixture, cx));
                cx.background_executor().timer(Duration::from_millis(400)).await;
                if matches!(stage.as_str(), "look" | "instructions-look") {
                    for _ in 0..2 {
                        let _ = window.update(cx, |shell, _, cx| shell.setup_review(cx));
                        cx.background_executor().timer(Duration::from_millis(100)).await;
                    }
                }
            }
            // COOP_GUI_SECRETS runs a script on the Loadout page of a scratch project, steps split
            // by ";": each is one press or typed field (see `Shell::secret_step`), "wait=<seconds>"
            // waits, and "film=<seconds>" saves every frame that differs from the one before into
            // COOP_GUI_FILM, named by the step it follows and the time since that step.
            #[cfg(feature = "shots")]
            if let Ok(script) = std::env::var("COOP_GUI_SECRETS") {
                use std::hash::{Hash, Hasher};
                let any: gpui::AnyWindowHandle = window.into();
                let dir = std::env::var("COOP_GUI_FILM").unwrap_or_else(|_| "/tmp".into());
                let (mut last, mut at, mut label) = (0u64, 0usize, String::from("start"));
                for step in script.split(';').map(str::trim).filter(|s| !s.is_empty()) {
                    let (name, value) = step.split_once('=').unwrap_or((step, ""));
                    match name {
                        "wait" => cx.background_executor().timer(Duration::from_secs_f32(value.parse().unwrap_or(1.))).await,
                        "film" => {
                            let begun = std::time::Instant::now();
                            let long = Duration::from_secs_f32(value.parse().unwrap_or(3.));
                            let mut tiles: Vec<image::RgbaImage> = Vec::new();
                            while begun.elapsed() < long {
                                let frame = cx.update_window(any, |_, window, cx| {
                                    window.draw(cx).clear(cx);
                                    capture(window)
                                });
                                if let Ok(Ok(image)) = frame {
                                    let mut hash = std::collections::hash_map::DefaultHasher::new();
                                    image.as_raw().hash(&mut hash);
                                    let hash = hash.finish();
                                    if hash != last {
                                        last = hash;
                                        let small = image::imageops::resize(&image, image.width() / 2, image.height() / 2, image::imageops::FilterType::Triangle);
                                        let path = format!("{dir}/{at:02}-{label}-{:05}.png", begun.elapsed().as_millis());
                                        let _ = small.save(&path);
                                        tiles.push(small);
                                        let trace = window.update(cx, |shell, _, _| shell.secret_trace()).unwrap_or_default();
                                        eprintln!("frame {path} {trace}");
                                    }
                                }
                                cx.background_executor().timer(Duration::from_millis(40)).await;
                            }
                            // Every frame of this film side by side, in order, two to a row.
                            if tiles.len() > 1 {
                                let (w, h) = (tiles[0].width(), tiles[0].height());
                                let mut sheet = image::RgbaImage::from_pixel(w * 2 + 8, (h + 8) * tiles.len().div_ceil(2) as u32, image::Rgba([90, 90, 90, 255]));
                                for (i, tile) in tiles.iter().enumerate() {
                                    image::imageops::replace(&mut sheet, tile, ((i % 2) as u32 * (w + 8)) as i64, ((i / 2) as u32 * (h + 8)) as i64);
                                }
                                let _ = sheet.save(format!("{dir}/sheet-{at:02}-{label}.png"));
                            }
                        }
                        _ => {
                            at += 1;
                            label = name.to_string();
                            eprintln!("step {at} {step}");
                            let _ = window.update(cx, |shell, window, cx| shell.secret_step(name, value, window, cx));
                        }
                    }
                }
            }
            // COOP_GUI_TASKS sets up the Tasks page for a shot: "group=project,backlog,new,open=<title part>".
            if let Ok(spec) = std::env::var("COOP_GUI_TASKS") {
                let _ = window.update(cx, |shell, window, cx| {
                    let show_startup = |shell: &ui::Shell, thread: &mut std::sync::Arc<acp::Thread>, project: &str, _stage: &str| {
                        let world = shell.shared().world.lock().unwrap_or_else(|e| e.into_inner());
                        if let Some(p) = world.project(project) {
                            std::sync::Arc::get_mut(thread).unwrap().spec.dir = p.path.clone();
                        }
                        #[cfg(feature = "shots")]
                        thread.show_startup(_stage == "stalled");
                    };
                    for part in spec.split(',') {
                        match part.split_once('=').unwrap_or((part, "")) {
                            ("group", "project") => shell.task_group = model::TaskGroup::Project,
                            ("group", "forks") => shell.task_group = model::TaskGroup::Forks,
                            ("plan", project) if shell.mode == ui::Mode::Demo => {
                                shell.set_scope(Some(project.into()), None, cx);
                                let id = shell.shared().world.lock().ok().and_then(|w| w.project(project)?.tasks.iter()
                                    .find(|t| t.state == model::TaskState::Todo && t.worker.is_none() && t.fork.is_none()).map(|t| t.id.clone()));
                                shell.plan_tasks(project, None, id.as_deref(), window, cx);
                                shell.save_fork_name(cx);
                            }
                            ("group", "label") => shell.task_group = model::TaskGroup::Label,
                            ("group", "timeline") => shell.task_group = model::TaskGroup::Timeline,
                            ("group", "screens") => shell.task_group = model::TaskGroup::Screens,
                            // "rows=label": how the Timeline groups its rows. "unfold=<name>": opens that group's row.
                            ("rows", by) => {
                                let found = model::TaskGroup::GROUPINGS.into_iter().find(|g| g.1.eq_ignore_ascii_case(by));
                                shell.timeline_by = found.map_or(shell.timeline_by, |g| g.0)
                            }
                            ("unfold", name) => drop(shell.timeline_open.insert(name.to_string())),
                            // "screens=<dir>": each folder in it, with a title.txt and a screenshots/ folder,
                            // becomes the pictures of a finished task, newest task first.
                            ("screens", dir) => {
                                let mut samples: Vec<std::path::PathBuf> = std::fs::read_dir(dir)
                                    .into_iter()
                                    .flatten()
                                    .flatten()
                                    .map(|e| e.path())
                                    .filter(|p| p.is_dir())
                                    .collect();
                                samples.sort();
                                shell.shared().update(|w| {
                                    let mut done: Vec<(usize, usize, String)> = Vec::new();
                                    for (pi, p) in w.projects.iter().enumerate() {
                                        for (ti, t) in p.tasks.iter().enumerate().filter(|(_, t)| t.state == model::TaskState::Done) {
                                            done.push((pi, ti, model::task_target(&t.id).1.to_string()));
                                        }
                                    }
                                    done.sort_by(|a, b| b.2.cmp(&a.2));
                                    // A sample with an `in-progress` file is work not done yet.
                                    let open: Vec<(usize, usize)> = w
                                        .projects
                                        .iter()
                                        .enumerate()
                                        .flat_map(|(pi, p)| {
                                            let open = p.tasks.iter().enumerate().filter(|(_, t)| t.state == model::TaskState::InProgress);
                                            open.map(move |(ti, _)| (pi, ti))
                                        })
                                        .collect();
                                    let (mut done, mut open) = (done.into_iter().map(|(pi, ti, _)| (pi, ti)), open.into_iter());
                                    for sample in &samples {
                                        let place = if sample.join("in-progress").exists() { open.next() } else { done.next() };
                                        let Some((pi, ti)) = place else { continue };
                                        let t = &mut w.projects[pi].tasks[ti];
                                        t.title = std::fs::read_to_string(sample.join("title.txt")).unwrap_or_default().trim().to_string();
                                        let shots = model::read_shots(&sample.join("screenshots"));
                                        t.more.shots =
                                            shots.iter().map(|p| model::Shot { path: p.clone(), key: model::shot_key(p) }).collect();
                                        t.docs.get_or_insert_with(Default::default).shots = shots;
                                    }
                                });
                            }
                            // "seen=<title part>", "seen-half=<title part>": that task's shown pictures, or half of
                            // them, opened. "visit-seen=<title part>": all opened while it was on the Screens view.
                            (how @ ("seen" | "seen-half" | "visit-seen"), title) => {
                                let found = task_titled(shell, title);
                                let (project, id, shots) = found.unwrap_or_default();
                                let paths: Vec<String> = shots.iter().map(|s| s.path.clone()).collect();
                                let shown = model::shown_shots(&paths);
                                let take = if how == "seen-half" { shown.len() / 2 } else { shown.len() };
                                let keys = shown.iter().take(take).filter_map(|p| shots.iter().find(|s| s.path == *p)?.key.clone());
                                if how == "visit-seen" {
                                    shell.screens_visit.borrow_mut().insert((project, id));
                                }
                                shell.mark_seen(keys.collect::<Vec<_>>(), cx);
                            }
                            // "screen=<title part>": the viewer on that task's first picture, opened from the Screens
                            // view, with a box drawn for a comment; "send-note=<text>" adds the comment.
                            ("screen", title) => {
                                let found = task_titled(shell, title);
                                if let Some((project, id, shots)) = found {
                                    let paths: Vec<String> = shots.iter().map(|s| s.path.clone()).collect();
                                    shell.open_screen(&project, &id, paths, 0, cx);
                                    if let Some(view) = shell.lightbox.as_mut() {
                                        view.noting = true;
                                        view.mark = Some((380.0, 260.0, 1500.0, 900.0));
                                    }
                                }
                            }
                            ("send-note", text) => {
                                shell.shot_input.update(cx, |i, cx| i.set_text(text, cx));
                                shell.send_shot_note(cx);
                            }
                            ("close-viewer", _) => shell.close_lightbox(cx),
                            ("show-seen", _) => shell.screens_show_seen = true,
                            // "pick-screens": the Screens view on every task with screenshots, as an agent's offer opens it.
                            ("pick-screens", _) => {
                                let pick: Vec<(String, String)> = {
                                    let shared = shell.shared().clone();
                                    let world = shared.world.lock().unwrap_or_else(|e| e.into_inner());
                                    world
                                        .projects
                                        .iter()
                                        .flat_map(|p| p.tasks.iter().map(move |t| (p, t)))
                                        .filter(|(_, t)| !t.more.shots.is_empty())
                                        .map(|(p, t)| (p.name.clone(), t.id.clone()))
                                        .collect()
                                };
                                shell.show_screens(pick, cx);
                            }
                            // "feed-scroll=<points>": the Screens view scrolled down.
                            ("feed-scroll", y) => shell
                                .scroll("screens-feed")
                                .handle
                                .set_offset(gpui::point(gpui::px(0.), gpui::px(-y.parse::<f32>().unwrap_or(0.)))),
                            // "accounts-scroll=<points>": the Accounts page scrolled down.
                            ("accounts-scroll", y) => shell
                                .scroll("accounts")
                                .handle
                                .set_offset(gpui::point(gpui::px(0.), gpui::px(-y.parse::<f32>().unwrap_or(0.)))),
                            // "rail-scroll=<points>": the rail's project list scrolled down.
                            ("rail-scroll", y) => shell
                                .scroll("projects")
                                .handle
                                .set_offset(gpui::point(gpui::px(0.), gpui::px(-y.parse::<f32>().unwrap_or(0.)))),
                            ("days", n) => shell.timeline_days = n.parse().unwrap_or(7),
                            // "done=<n>": n more finished tasks in the first project.
                            ("done", n) => {
                                let mut world = shell.shared().world.lock().unwrap_or_else(|e| e.into_inner());
                                demo::add_finished(&mut world, n.parse().unwrap_or(0))
                            }
                            // "stacked=<n>": n more commits, minutes apart, on the newest task commit's task.
                            ("stacked", n) => {
                                let mut world = shell.shared().world.lock().unwrap_or_else(|e| e.into_inner());
                                demo::stack_commits(&mut world, n.parse().unwrap_or(0))
                            }
                            // "down=<px>": the timeline's rows scrolled down that far.
                            ("down", n) => {
                                let down = px(-n.parse::<f32>().unwrap_or(0.));
                                shell.scroll("timeline").handle.set_offset(gpui::point(px(0.), down))
                            }
                            // The timeline moved by some days and zoomed by a factor.
                            ("pan", n) => shell.timeline_pan = n.parse().unwrap_or(0.0),
                            ("zoom", n) if shell.lightbox.is_none() => shell.timeline_scale = n.parse().unwrap_or(1.0),
                            ("backlog", _) => shell.show_backlog = true,
                            // "release=unreleased" or "release=<tag>": the tasks of that release; "releases": its menu open.
                            ("release", "unreleased") => shell.task_release = Some(model::ReleasePick::Unreleased),
                            ("release", tag) => {
                                let pick = {
                                    let world = shell.shared().world.lock().unwrap_or_else(|e| e.into_inner());
                                    let p = world.projects.iter().find(|p| p.releases.iter().any(|t| t.name == tag));
                                    p.map(|p| model::ReleasePick::Tag(p.name.clone(), tag.to_string()))
                                };
                                shell.task_release = pick;
                            }
                            ("releases", _) => shell.run_menu = Some("releases"),
                            // "picker=<dir>": the viewer on the pictures in that folder, choosing what to compare with.
                            ("picker", dir) => {
                                let mut shots: Vec<String> = std::fs::read_dir(dir)
                                    .into_iter()
                                    .flatten()
                                    .flatten()
                                    .map(|e| e.path().to_string_lossy().into_owned())
                                    .filter(|p| p.ends_with(".png"))
                                    .collect();
                                shots.sort();
                                shell.open_lightbox(shots, 0, cx);
                                shell.lightbox_compare(cx);
                            }
                            // "consoles=<n>": that many finished commands' tabs, the last one open.
                            // "consoles-failed=<n>": the same, and the one before the last fails (with one, that one).
                            (how @ ("consoles" | "consoles-failed"), n) => {
                                let n = n.parse::<usize>().unwrap_or(0);
                                for k in 1..=n {
                                    let fails = if how == "consoles-failed" && k == n.saturating_sub(1).max(1) { "; exit 2" } else { "" };
                                    // COOP_GUI_CONSOLE_CMD: what the last one runs, to draw a console
                                    // full of real output and measure it.
                                    let script = std::env::var("COOP_GUI_CONSOLE_CMD").ok().filter(|_| k == n).unwrap_or_else(|| format!("echo check {k}{fails}"));
                                    let argv = ["sh".to_string(), "-c".to_string(), script];
                                    if let Some(c) = shell.start_console(&format!("Check {k} · atlas-api"), "/tmp", &argv, false, cx) {
                                        shell.show_console(c, cx);
                                    }
                                }
                            }
                            // "work=running|failed|seen": background work in the bottom bar's list, run by
                            // nothing: two running and one finished; or one failed the person has not
                            // seen, or has. "work-list" opens the list.
                            // "uncommitted=N": every project's checkout has N files with uncommitted
                            // changes; "uncommitted=?" is a read that failed.
                            ("uncommitted", n) => {
                                let paths: Vec<String> = shell.shared().world.lock().map(|w| w.projects.iter().map(|p| p.path.clone()).collect()).unwrap_or_default();
                                for path in paths {
                                    shell.changed.insert(path, n.parse().ok());
                                }
                            }
                            ("work", how) => {
                                let at = |p: &str| shell.project_path(p).unwrap_or_default();
                                let ran = |label: &str, p: &str, exit, ago, took| {
                                    ui::Console::ran_ago(&format!("{label} · {p}"), &at(p), &["Step 1 of 3", "Step 2 of 3"], exit, ago, took)
                                };
                                let mut staged = vec![ran("Services", "dispatch", Some(0), 1500, 42)];
                                match how {
                                    "running" => staged.extend([ran("Box build", "atlas-api", None, 130, 0), ran("Services", "ledger", None, 40, 0)]),
                                    "failed" | "seen" => {
                                        let failed = ran("Box build", "ledger", Some(1), 300, 74);
                                        failed.work.seen.store(how == "seen", std::sync::atomic::Ordering::Relaxed);
                                        staged.push(failed);
                                    }
                                    // "work=waiting": two boxes that need a build, one already approved.
                                    "waiting" => {
                                        staged.push(ran("Box build", "atlas-api", None, 11, 0));
                                        shell.demo.update(|w| {
                                            for (name, approved) in [("ledger", true), ("orbit-web", false)] {
                                                if let Some(p) = w.projects.iter_mut().find(|p| p.name == name) {
                                                    let command: &[&str] =
                                                        if approved { &["coop", "build", "--approved-only"] } else { &["coop", "build", "--egress", "filtered"] };
                                                    p.box_build = Some(model::BoxBuild {
                                                        reason: "The box image is older than its files.".into(),
                                                        command: command.iter().map(|s| s.to_string()).collect(),
                                                        refused: false,
                                                        approved,
                                                    });
                                                }
                                            }
                                        });
                                    }
                                    _ => {}
                                }
                                shell.consoles.extend(staged);
                            }
                            ("work-list", _) => shell.run_menu = Some("strip-work"),
                            // A fork's log, followed.
                            #[cfg(feature = "shots")]
                            ("log", _) => {
                                let lines = ["Preparing task environment", "  ✓ No secret paths to hide", "Configuring network access", "  Filtered by default.", "  ✓ OpenAI endpoints allowed", "⚙ git status", "⚙ make test"];
                                shell.show_console(ui::Console::canned("Fork loop · search · atlas-api", &lines), cx);
                            }
                            // The console after a command that printed a few lines. Live mode only.
                            ("console", _) => shell.console("Loop · Say hi", "/tmp", &["sh".to_string(), "-c".to_string(), std::env::var("COOP_GUI_CONSOLE_CMD").unwrap_or_else(|_| "echo first line; seq 1 30; echo a long line that should wrap when the window is narrow enough to need it: the quick brown fox jumps over the lazy dog again and again and again and again and again and again and again and again and again and again".to_string())], false, cx),
                            ("discard", _) => shell.confirm_discard = true,
                            // The Review page's merge asked, before the second press.
                            ("merge", _) => shell.confirm_merge = true,
                            // "said-files=<dir>": the drawer's conversation run in that folder, with
                            // messages that name files in it, one of them gone.
                            ("said-files", dir) => {
                                // The folder is the project's, so its pictures get thumbnails.
                                if let Some(p) = shell.shared().world.lock().unwrap().projects.iter_mut().find(|p| p.name == "atlas-api") {
                                    p.path = dir.to_string();
                                }
                                shell.show_agent("atlas-api", cx);
                                let t = acp::Thread::open(acp::Spec { dir: dir.to_string(), ..Default::default() });
                                let shot = "Screenshot 2026-12-14 at 19.45.42.png";
                                t.push(acp::Item::You(format!("[@{shot}](.agent/tmp/attachments/{shot}) what show will do?")));
                                t.push(acp::Item::Agent("It opens the picture.".into()));
                                let files = "[@before.png](before.png) [@after.png](after.png) [@notes.md](notes.md) [@gone.png](gone.png)";
                                t.push(acp::Item::You(format!("{files} compare these two, read the notes and the old one")));
                                shell.project_threads.insert("atlas-api".into(), t);
                            }
                            // "dock=<pt>": a drawer height dragged earlier, as a taller window left it.
                            ("dock", h) => shell.dock_h = h.parse().unwrap_or(ui::CONSOLE_H),
                            // "all-agent": the All Projects conversation in the drawer;
                            // "all-agent=handoff" with the preview of its handoff open,
                            // "all-agent=out" with one project left out.
                            ("all-agent", how) => {
                                shell.set_scope(None, None, cx);
                                shell.show_simulated_all(cx);
                                if how == "out" {
                                    let dir = shell.shared().world.lock().unwrap().project("dispatch").map(|p| p.path.clone()).unwrap_or_default();
                                    shell.all_toggle(&dir, cx);
                                }
                                if how == "handoff" {
                                    shell.preview_handoff((0, 0, 0), "ledger Find why the csv-export fork fails its checks and fix it. Start with the output of the failing check.", cx);
                                }
                            }
                            // "voice": the Super Agent's message box while it is dictated into;
                            // "voice=idle" the same box with only its microphone, "voice=menu" with its menu open.
                            ("voice", how) => {
                                let fake = std::sync::Arc::new(voice::Fake::default());
                                shell.voice_fake = Some(fake.clone());
                                shell.show_agent("atlas-api", cx);
                                shell.agent_input.update(cx, |i, cx| i.set_text("Fix the failing test first.", cx));
                                if how == "menu" {
                                    shell.run_menu = Some("mic-menu-1");
                                } else if how != "idle" {
                                    shell.voice_start(1, cx);
                                    fake.hear(voice::Heard::Ready);
                                    fake.hear(voice::Heard::Partial("Then update the changelog and".into()));
                                    fake.hear(voice::Heard::Level(0.09));
                                }
                            }
                            // The drawer with a project's conversation.
                            // "start=<project>": the card of that project's Start, open.
                            ("start", project) => {
                                // "start=<project>+agent": with the card's agent menu open.
                                let (project, menu) = project.split_once('+').map_or((project, None), |(p, m)| (p, Some(m)));
                                shell.queue_with = Some(project.to_string());
                                if menu == Some("agent") {
                                    let dir = shell.shared().world.lock().unwrap().project(project).map(|p| p.path.clone()).unwrap_or_default();
                                    shell.toggle_picker(5, "agent", &dir, cx);
                                }
                            }
                            ("box-pending" | "box-building" | "box-review" | "box-history", _) => {
                                shell.show_agent("atlas-api", cx);
                                #[cfg(feature = "shots")]
                                if let Some(t)=shell.project_threads.get("atlas-api") {
                                    t.show_box_wait(part);
                                }
                                shell.dock_full=true;
                            }
                            ("box-approval", _) => {
                                shell.review_box("atlas-api", "/demo", false, cx);
                            }
                            ("agent", how) => {
                                shell.show_agent("atlas-api", cx);
                                if let Some(t) = shell.project_threads.get("atlas-api") {
                                    t.push(acp::Item::You("What is stuck?".into()));
                                    t.push(acp::Item::Tool("tasks_list".into()));
                                    t.push(acp::Item::Agent("Two tasks wait for your answer, and the csv-export fork failed its checks.".into()));
                                    // "agent=asks": a long answer whose question is far above its end.
                                    if how == "asks" {
                                        t.push(acp::Item::You("Clean up the export code.".into()));
                                        let rest: String = (1..=40).map(|n| format!("Step {n} of the plan changes one module and its test.\n\n")).collect();
                                        t.push(acp::Item::Agent(format!("I can do it two ways.\n\n{rest}Should the old CSV columns stay, or may I drop them?\n\n{rest}That is the whole plan.")));
                                    }
                                    // "agent=held": three messages wait in a queue that paused with coop's notice.
                                    if how == "held" {
                                        let to = queue::To::Agent("atlas-api".into());
                                        for text in ["How are you?", "hi", "And the changelog?"] {
                                            shell.queues.add(to.clone(), queue::Queued { auto_forks: None, id: 0, text: text.into(), files: Vec::new(), dir: String::new() });
                                        }
                                        shell.queues.pause(&to, "The agent restarted — send your message again.");
                                    }
                                    // "agent=huge": a conversation of 2,000 messages and steps, drawn at its end.
                                    if how == "huge" {
                                        for n in 1..=500 {
                                            t.push(acp::Item::You(format!("And question {n}?")));
                                            t.push(acp::Item::Tool(format!("rg -n \"question {n}\" src")));
                                            t.push(acp::Item::Tool(format!("sed -n 1,40p src/answer_{n}.rs")));
                                            let file = format!("`src/answer_{n}.rs`");
                                            let said = format!("Answer {n}.\n\n- {file} holds it.\n- A test covers it.");
                                            t.push(acp::Item::Agent(said));
                                        }
                                    }
                                    // "agent=screens", after "screens=<dir>": the agent offers those tasks' screenshots.
                                    if how == "screens" {
                                        let named: Vec<String> = {
                                            let shared = shell.shared().clone();
                                            let world = shared.world.lock().unwrap_or_else(|e| e.into_inner());
                                            world
                                                .projects
                                                .iter()
                                                .flat_map(|p| p.tasks.iter().filter(|t| !t.more.shots.is_empty()).map(move |t| (p, t)))
                                                .map(|(p, t)| {
                                                    if p.name == "atlas-api" { t.id.clone() } else { format!("{}/{}", p.name, t.id) }
                                                })
                                                .collect()
                                        };
                                        t.push(acp::Item::You("Show me today's GUI changes with before and after screenshots".into()));
                                        t.push(acp::Item::Agent(format!(
                                            "{} tasks changed the desktop app today and saved screenshots.\n\n```actions\nscreens {}\n```",
                                            named.len(),
                                            named.join(" ")
                                        )));
                                    }
                                    // "agent=reopen": a Reopen offer coop refused, with its follow-up task;
                                    // "agent=reopen-made": that task filed. "agent=reopen-known",
                                    // below. "agent=reopen-running",
                                    // "agent=reopen-busy" and "agent=reopen-failed": a Reopen at work, one
                                    // another co:op job kept from going through, and one coop refused.
                                    if how.starts_with("reopen") {
                                        let done = {
                                            let world = shell.shared().world.lock().unwrap_or_else(|e| e.into_inner());
                                            let p = world.project("atlas-api");
                                            let done = p.and_then(|p| p.tasks.iter().find(|t| t.state == model::TaskState::Done));
                                            done.map(|t| (t.id.clone(), t.title.clone(), t.path.clone()))
                                        };
                                        if let Some((id, title, path)) = done {
                                            // "agent=reopen-known": three commits carry the task's trailer, so
                                            // the offer files a follow-up in place of a Reopen coop refuses.
                                            if how == "reopen-known" {
                                                let task = id.clone();
                                                shell.demo.update(|w| {
                                                    let Some(one) = w.shipped.iter().find(|c| c.project == "atlas-api").cloned() else { return };
                                                    for n in 0..3 {
                                                        let sha = format!("{:040x}", 0xfeed0 + n);
                                                        w.shipped.push(model::Shipped { sha, task: task.clone(), ..one.clone() });
                                                    }
                                                });
                                            }
                                            // These two name the project, so the offer finds the task by it: a
                                            // simulated conversation has no folder. "agent=reopen-plain" is the
                                            // same offer as a plain Reopen, for a before picture.
                                            let named = if matches!(how, "reopen-known" | "reopen-plain") { "atlas-api/" } else { "" };
                                            let feedback =
                                                "Add a native Fix missing tools button that installs what the check found missing.";
                                            t.push(acp::Item::You("The tools check should fix what it finds".into()));
                                            t.push(acp::Item::Agent(format!(
                                                "I can send that back to the task that added the check.\n\n\
                                                 ```actions\nreopen {named}{id} {feedback}\n```"
                                            )));
                                            let key = (t.key(), t.items().len() - 1, 1000);
                                            let reopening = match how {
                                                "reopen-running" => Some(model::Reopening::Running),
                                                "reopen-busy" => Some(model::Reopening::Busy),
                                                "reopen-failed" => Some(model::Reopening::Failed {
                                                    said: "A loop's final review is running.".into(),
                                                    output: "Could not reopen the task\n\nA loop's final review is running.".into(),
                                                }),
                                                _ => None,
                                            };
                                            if let Some(state) = reopening {
                                                if state == model::Reopening::Running {
                                                    shell.offers_taken.insert(key, ("reopen".into(), format!("{named}{id} {feedback}")));
                                                }
                                                shell.reopening.insert(key, state);
                                            }
                                            let state = if how == "reopen-made" {
                                                model::FollowUpState::Made(id.clone())
                                            } else {
                                                model::FollowUpState::Offered
                                            };
                                            let followup = model::FollowUp {
                                                project: "atlas-api".into(),
                                                dir: "~/Projects/atlas-api".into(),
                                                closed: id,
                                                title,
                                                queue: String::new(),
                                                path,
                                                feedback: feedback.into(),
                                                state,
                                            };
                                            if matches!(how, "reopen" | "reopen-made") {
                                                shell.followups.insert(key, followup);
                                            }
                                        }
                                    }
                                    // "agent=md": the agent answers with the markdown file COOP_GUI_MD names.
                                    if how == "md" {
                                        if let Some(text) = std::env::var("COOP_GUI_MD").ok().and_then(|f| std::fs::read_to_string(f).ok()) {
                                            t.push(acp::Item::Agent(text));
                                        }
                                    }
                                    // "agent=long": a conversation longer than the drawer, and a file in the message.
                                    if how == "long" {
                                        for n in 1..=4 {
                                            t.push(acp::Item::You(format!("And question {n}?")));
                                            t.push(acp::Item::Agent(format!("Answer {n}.\n\n- One point about it.\n- A second point.\n- A third point, so the drawer has to scroll.")));
                                        }
                                    }
                                }
                                if how == "subagents" {
                                    use acp::Item;
                                    let t = acp::Thread::shown(vec![
                                        Item::You("Check the examples and compare the results.".into()),
                                        Item::Agent("I’ll split this between three subagents.".into()),
                                        Item::Tool("Start subagent count_words".into()),
                                        Item::Tool("Start subagent sort_colors".into()),
                                        Item::Tool("Start subagent add_numbers".into()),
                                        Item::Tool("Complete subagent count_words".into()),
                                        Item::Tool("sendInput".into()),
                                        Item::Tool("wait".into()),
                                    ], acp::State::Working);
                                    for at in 2..=6 {
                                        if let Item::Tool(title) = &t.items()[at] {
                                            let mut event = serde_json::json!({"title":title});
                                            if at == 6 {
                                                event["rawInput"] = serde_json::json!({"senderThreadId":"sort_colors","receiverThreadIds":["count_words"]});
                                            }
                                            t.note_detail(at, &event);
                                        }
                                    }
                                    shell.project_threads.insert("atlas-api".into(), t);
                                }
                                // "agent=command-runs": the agent runs a shell command.
                                if how == "command-runs" {
                                    let t = acp::Thread::shown(
                                        vec![
                                            acp::Item::You("Which section covers code?".into()),
                                            acp::Item::Agent("I’ll read only the code section.".into()),
                                            // text: a shell command as an agent types it
                                            acp::Item::Tool("sed -n '/^SECTION code$/,/^END$/p' samples.md".into()),
                                        ],
                                        acp::State::Working,
                                    );
                                    #[cfg(feature = "shots")]
                                    t.show_command();
                                    shell.project_threads.insert("atlas-api".into(), t);
                                }
                                // "agent=plan": commands the agent answered with no words, and plan mode on.
                                // "agent=all": the All projects conversation before its first message.
                                if how == "plan" {
                                    let t = acp::Thread::shown(
                                        vec![
                                            acp::Item::You("/goal Ship the CSV export".into()),
                                            acp::Item::Coop("Goal set".into()),
                                            acp::Item::You("/plan".into()),
                                            acp::Item::Coop("Plan mode is on".into()),
                                        ],
                                        acp::State::Waiting,
                                    );
                                    #[cfg(feature = "shots")]
                                    t.show_plans();
                                    shell.project_threads.insert("atlas-api".into(), t);
                                }
                                if how == "all" {
                                    shell.project_threads.insert(views::all_projects::KEY.into(), acp::Thread::shown(Vec::new(), acp::State::Waiting));
                                    shell.show_agent(views::all_projects::KEY, cx);
                                }
                                // "agent=preview": the agent offers a preview of fork quota, and of a fork
                                // atlas-api does not have, which draws no button. An offer names a fork of
                                // the conversation's own project, so this one runs in the project's folder.
                                if how == "preview" {
                                    let dir = shell.shared().world.lock().unwrap().project("atlas-api").map(|p| p.path.clone()).unwrap_or_default();
                                    let t = acp::Thread::open(acp::Spec { dir, ..Default::default() });
                                    t.push(acp::Item::You("Can I try the quota fork before I merge it?".into()));
                                    t.push(acp::Item::Agent(
                                        "Fork quota is ready. Start its preview to use it in the browser before you merge.\n\n```actions\npreview quota\npreview no-such-fork\n```".into(),
                                    ));
                                    shell.project_threads.insert("atlas-api".into(), t);
                                }
                                // "agent=secret": the agent offers the cards of two secrets atlas-api
                                // lists, one that needs a value and one that has it, and of one it does not list.
                                if how == "secret" {
                                    shell.shared().update(|w| demo::secrets(w, "atlas-api"));
                                    let dir = shell.shared().world.lock().unwrap().project("atlas-api").map(|p| p.path.clone()).unwrap_or_default();
                                    let t = acp::Thread::open(acp::Spec { dir, ..Default::default() });
                                    t.push(acp::Item::You("Set up the Stripe test key so the checkout tests can run.".into()));
                                    t.push(acp::Item::Agent(
                                        "I listed `STRIPE_TEST_KEY` in the project file for the two requests the checkout tests make. Type its value below, then approve the changed project file.\n\n```actions\nsecret STRIPE_TEST_KEY\nsecret GH_TOKEN\nsecret NOT_LISTED\napprove\n```".into(),
                                    ));
                                    shell.project_threads.insert("atlas-api".into(), t);
                                    shell.dock_full = true;
                                }
                                // "agent=mcp": the agent asks for an MCP server atlas-api does not have,
                                // and offers one with an address co:op does not take, which draws nothing.
                                if how == "mcp" {
                                    shell.shared().update(|w| demo::loadout(w, "atlas-api"));
                                    let dir = shell.shared().world.lock().unwrap().project("atlas-api").map(|p| p.path.clone()).unwrap_or_default();
                                    let t = acp::Thread::open(acp::Spec { dir, ..Default::default() });
                                    t.push(acp::Item::You("Fix the paging bug from the ticket and add a test.".into()));
                                    t.push(acp::Item::Agent(
                                        "The empty page comes from `list.go`, where the last cursor is returned even when there are no rows. The task links a Notion page that I cannot open yet.\n\n```actions\nmcp notion https://mcp.notion.com/mcp I need the page behind this task to check the edge cases.\nmcp wiki http://10.0.0.4/mcp I need it.\n```".into(),
                                    ));
                                    shell.project_threads.insert("atlas-api".into(), t);
                                    shell.dock_full = true;
                                }
                                // "agent=working": the same conversation, still answering.
                                if how == "working" {
                                    let said = shell.project_threads.get("atlas-api").map(|t| t.items().to_vec()).unwrap_or_default();
                                    shell.project_threads.insert("atlas-api".into(), acp::Thread::shown(said, acp::State::Working));
                                }
                                if how == "long" {
                                    shell.attach_files(vec!["/tmp/before.png".into()], 1, cx);
                                    shell.agent_input.update(cx, |f, cx| f.insert("what about this one?", cx));
                                }
                                // "agent=file" and "agent=command": the list of files or commands open
                                // over the message box, its second row picked.
                                if let Some(text) = match how { "file" => Some("compare this with @lim"), "command" => Some("/"), _ => None } {
                                    shell.agent_input.update(cx, |f, cx| f.insert(text, cx));
                                    shell.suggest_open(1, cx);
                                    shell.suggest_nudge(1, input::Nudge::Down, cx);
                                }
                            }
                            // Several cards picked: "pick=todo" two todo tasks, "pick=mixed" one with an idea.
                            ("pick", kind) => {
                                let found = {
                                    let world = shell.shared().world.lock().unwrap_or_else(|e| e.into_inner());
                                    world.projects.iter().find(|p| p.tasks.iter().filter(|t| t.state == model::TaskState::Todo).count() >= 2 && !p.backlog.is_empty()).map(|p| {
                                        let mut ids: Vec<(String, String)> = p.tasks.iter().filter(|t| t.state == model::TaskState::Todo).take(2).map(|t| (p.name.clone(), t.id.clone())).collect();
                                        if kind == "mixed" {
                                            ids[1] = (p.name.clone(), p.backlog[0].id.clone());
                                        }
                                        ids
                                    })
                                };
                                for (project, id) in found.unwrap_or_default() {
                                    shell.pick_task(&project, &id, cx);
                                }
                            }
                            // The timeline by agent, or only what waits for the person.
                            // A stack of dragged cards, as it looks in the pointer.
                            ("stack", n) => shell.stack_preview = views::tasks::stack_preview(shell, n.parse().unwrap_or(3), cx),
                            // The open task with a conversation under way.
                            ("thread", stage) => {
                                let (up, stage) = (stage.ends_with("-up"), stage.trim_end_matches("-up"));
                                if let Some(key) = shell.task.clone() {
                                    use acp::{Item, State};
                                    let mut said = vec![Item::You("Is option B safe if two workers close at once?".into()), Item::Tool("Read task.md".into()), Item::Tool("Read decision.md".into()), Item::Tool("grep -n lease internal/tasks".into()), Item::Agent("Yes. The lease is taken before the close, so the second worker is refused.\n\n- Option A needs a new lock file.\n- Option B reuses the lease.\n\nI would pick **B**. The config would read:\n\n```yaml\nchecks:\n  - name: static\n    run: make check-static\n```\n\nThe old line keeps working.".into()), Item::You("Show me every kind of block.".into()), Item::Agent(std::env::var("COOP_GUI_MD").ok().and_then(|f| std::fs::read_to_string(f).ok()).map(|text| demo_ids(shell, &key.0, text)).unwrap_or_else(|| "## Sample\n\n**Bold**, *italic*, ~~gone~~, `code` and a [link](https://example.com).\n\n> A quote.\n\n- [x] Done\n- [ ] Open\n\n| State | Count |\n|:--|--:|\n| Todo | 1 |\n\n```diff\n- old\n+ new\n```".to_string())), Item::Note("Changed in the checkout during this answer: src/export.rs".into()), Item::You("Add that to the task's approach, and see [@before.png](shots/before.png) for the old look.".into())];
                                    // A reply given to look at stays the last thing said, so its question can be answered.
                                    if std::env::var("COOP_GUI_MD").is_ok() {
                                        said.truncate(said.len() - 2);
                                    }
                                    // What the person said to it, for an answered question.
                                    if let Some(reply) = std::env::var("COOP_GUI_REPLY").ok().and_then(|f| std::fs::read_to_string(f).ok()) {
                                        said.push(Item::You(reply.trim().to_string()));
                                        said.push(Item::Agent("Noted.".into()));
                                    }
                                    // A second reply after it, for what two replies with the same parts do.
                                    if let Some(after) = std::env::var("COOP_GUI_MD_AFTER").ok().and_then(|f| std::fs::read_to_string(f).ok()) {
                                        said.push(Item::You("Again.".into()));
                                        said.push(Item::Agent(after));
                                    }
                                    // COOP_GUI_COOP names a file of co:op notices, one per paragraph, said after the rest.
                                    if let Some(notices) = std::env::var("COOP_GUI_COOP").ok().and_then(|f| std::fs::read_to_string(f).ok()) {
                                        said.extend(notices.split("\n\n\n").filter(|n| !n.trim().is_empty()).map(|n| Item::Coop(n.trim().to_string())));
                                    }
                                    let state = match stage { "starting" | "stalled" => State::Starting, "failed" => State::Failed("No provider is signed in".into()),
                                        // "thread=crashed": a stop that starting again fixes.
                                        "crashed" => State::Failed("The agent's session ended before it answered".into()), "waiting" => State::Waiting, _ => State::Working };
                                    let mut thread = acp::Thread::shown_in(&shell.shared().world.lock().unwrap_or_else(|e| e.into_inner()).project(&key.0).map(|p| p.path.clone()).unwrap_or_default(), said, state);
                                    if matches!(stage, "starting" | "stalled") {
                                        show_startup(shell, &mut thread, &key.0, stage);
                                    }
                                    // COOP_GUI_USAGE is "used/size/cost", for a picture of the context meter.
                                    if let Some(u) = std::env::var("COOP_GUI_USAGE").ok().map(|u| u.split('/').filter_map(|n| n.parse::<f64>().ok()).collect::<Vec<f64>>()).filter(|u| u.len() == 3) {
                                        thread.set_usage(u[0] as u64, u[1] as u64, u[2]);
                                    }
                                    thread.set_detail(3, "**Ran**\n\n```sh\ngrep -n lease internal/tasks\n```\n\n**Result**\n\n```\ninternal/tasks/lease.go:12:func takeLease(dir string) (*Lease, error) {\ninternal/tasks/close.go:48:\tlease, err := takeLease(dir)\n```");
                                    thread.set_detail(2, "**Result**\n\n`decision.md`\n\n```diff\n- Option B: reuse the lease\n+ Option B: reuse the lease (picked)\n```");
                                    if stage == "working" {
                                        thread.show_plan(vec![("Read the task and the decision".into(), 2), ("Compare the two options".into(), 1), ("Write the recommendation".into(), 0)]);
                                        shell.attach_to_message(vec!["/tmp/before.png".into()], cx);
                                        shell.thread_input.update(cx, |f, cx| f.insert("why can I not select text there?", cx));
                                    }
                                    shell.threads.insert(key, thread);
                                    shell.thread_follow.set(true);
                                    // "thread=waiting-up": the same, read from a little above its end.
                                    if up {
                                        shell.thread_follow.set(false);
                                        shell.scroll("task-body").handle.set_offset(gpui::point(gpui::px(0.), gpui::px(-1150.)));
                                    }
                                    shell.thread_drawn.set(u64::MAX);
                                }
                            }
                            // "queue=|<text>|<text>": each sent while the agent works in the open
                            // conversation (the drawer's, the fork's or the task's), an empty one as
                            // typed; "queue-stop" presses Stop; "queue-edit=<n>" opens one.
                            ("queue", list) => {
                                let fork = match (&shell.landing, shell.tab) {
                                    (Some(ui::Landing::Fork { .. }), ui::Tab::Activity) if shell.page == ui::Page::Review => true,
                                    _ => false,
                                };
                                for text in list.split('|') {
                                    let input = if shell.agent_open.is_some() {
                                        shell.agent_input.clone()
                                    } else if fork {
                                        shell.fork_input.clone()
                                    } else {
                                        shell.thread_input.clone()
                                    };
                                    if !text.is_empty() {
                                        input.update(cx, |i, cx| i.set_text(text, cx));
                                    }
                                    if shell.agent_open.is_some() {
                                        shell.send_agent(cx);
                                    } else if fork {
                                        shell.send_fork(cx);
                                    } else {
                                        shell.send_thread(cx);
                                    }
                                }
                            }
                            ("queue-stop", _) => shell.stop_thread(cx),
                            // "queue-now=<n>" presses Send now on the open conversation's nth queued
                            // message, "queue-now=all" Send all now.
                            ("queue-now", which) => {
                                let to = match (&shell.agent_open, &shell.landing, &shell.task) {
                                    (Some(project), _, _) => Some(crate::queue::To::Agent(project.clone())),
                                    (_, Some(ui::Landing::Fork { project, name }), _) if shell.page == ui::Page::Review => {
                                        Some(crate::queue::To::Fork(project.clone(), name.clone()))
                                    }
                                    (_, _, Some((project, id))) => Some(crate::queue::To::Task(project.clone(), id.clone())),
                                    _ => None,
                                };
                                if let Some(to) = to {
                                    let ids: Vec<u64> = shell.queues.line(&to).map(|l| l.items.iter().map(|m| m.id).collect()).unwrap_or_default();
                                    let chosen = if which == "all" { ids } else { ids.get(which.parse().unwrap_or(0)).copied().into_iter().collect() };
                                    shell.send_now(to, chosen, cx);
                                }
                            }
                            ("queue-edit", n) => {
                                if let Some((project, id)) = shell.task.clone() {
                                    let to = crate::queue::To::Task(project, id);
                                    let nth = shell.queues.line(&to).and_then(|l| l.items.get(n.parse().unwrap_or(0))).map(|m| m.id);
                                    if let Some(nth) = nth {
                                        shell.edit_queued(to, nth, window, cx);
                                    }
                                }
                            }
                            // The open fork's agent at one stage of answering comments.
                            ("chat", stage) => {
                                if let Some(ui::Landing::Fork { project, name }) = shell.landing.clone() {
                                    let said = ["I read the two comments on src/export.rs.", "▸ Read src/export.rs", "▸ Edit src/export.rs", "▸ go test ./...", "The retry loop now stops after five attempts, and the test covers the sixth.", "▸ git commit -m \"Stop the export retry after five attempts\""];
                                    use acp::{Item, State};
                                    let items: Vec<Item> = std::iter::once(Item::You("Two comments on src/export.rs: stop the retry loop after five tries, and name the constant.".into())).chain(said.iter().map(|l| match l.strip_prefix("▸ ") { Some(t) => Item::Tool(t.to_string()), None => Item::Agent(l.to_string()) })).collect();
                                    let thread = match stage {
                                        "starting" | "stalled" => {
                                            let mut t = acp::Thread::shown(items[..1].to_vec(), State::Starting);
                                            show_startup(shell, &mut t, &project, stage);
                                            t
                                        }
                                        "failed" => acp::Thread::shown(items[..1].to_vec(), State::Failed("No fork named \"csv-export\"".into())),
                                        "done" => acp::Thread::shown(items, State::Waiting),
                                        _ => acp::Thread::shown(items[..5].to_vec(), State::Working),
                                    };
                                    shell.fork_threads.insert((project, name), thread);
                                    shell.tab = ui::Tab::Activity;
                                }
                            }
                            // "guide": the held guide stays up, as if Control were held.
                            ("guide", _) => shell.guide_latched = true,
                            // "diagnostics": the Diagnostics page; "diagnostics=events" fills it with simulated
                            // events first, in memory only (demo).
                            ("diagnostics", how) => {
                                if how == "events" && mode == Mode::Demo {
                                    let dir = shell.project_path("ledger").unwrap_or_default();
                                    let lines = ["Running the project checks", "test ledger::balance ... FAILED", "1 of 214 tests failed", "exit status 2"];
                                    let checks = ui::Console::ran("Project checks · ledger", "make check", &dir, &lines, Some(2));
                                    diagnostics::stage_demo_events(&checks.text);
                                    shell.consoles.push(checks);
                                }
                                shell.open_diagnostics(cx);
                            }
                            // "users=writing|answered|missing": the open fork's agent was asked what changes
                            // for the person's users, and writes, gave or did not give that line.
                            ("users", stage) => {
                                if let Some(ui::Landing::Fork { project, name }) = shell.landing.clone() {
                                    use acp::{Item, State};
                                    let mut items = vec![Item::You("What changes for your users, and how can I try it?".into())];
                                    let state = match stage {
                                        "writing" => State::Working,
                                        "missing" => {
                                            items.push(Item::Agent("The fork adds a CSV export and quotes fields that hold a comma.".into()));
                                            State::Waiting
                                        }
                                        _ => {
                                            items.push(Item::Agent(demo::USERS_ANSWER.into()));
                                            State::Waiting
                                        }
                                    };
                                    let key = (project, name);
                                    shell.fork_threads.insert(key.clone(), acp::Thread::shown(items, state));
                                    shell.users_asked.insert(key, 0);
                                }
                            }
                            // Every session on the Boxes page with its containers listed.
                            ("boxes-open", _) => {
                                let all: Vec<String> = shell.shared().world.lock().map(|w| w.boxes.iter().map(|b| b.container.clone()).collect()).unwrap_or_default();
                                shell.box_open.extend(all);
                            }
                            // The nth recorded run open beside the Network page.
                            ("record", n) => {
                                let run = shell.shared().world.lock().ok().and_then(|w| w.net.runs.rows.get(n.parse::<usize>().unwrap_or(0)).map(|r| (r.project.clone(), r.id.clone())));
                                if let Some((project, id)) = run {
                                    shell.open_record(&project, &id, cx);
                                }
                            }
                            // The open diff: the nth file marked as viewed or folded, lines a-b
                            // marked for one comment, the review menu with a note typed in it.
                            ("viewed", n) | ("fold", n) => {
                                let path = shell.open_files().get(n.parse::<usize>().unwrap_or(0)).map(|f| f.path.clone());
                                if let Some(path) = path {
                                    if part.starts_with("viewed") { shell.toggle_viewed(&path, cx) } else { shell.toggle_fold(&path, cx) }
                                }
                            }
                            ("span", rows) => {
                                if let Some((a, b)) = rows.split_once('-').and_then(|(a, b)| Some((a.parse().ok()?, b.parse().ok()?))) {
                                    shell.comment_span(a, b, window, cx);
                                }
                            }
                            ("review", note) => {
                                shell.review_note.update(cx, |input, cx| input.set_text(note, cx));
                                shell.run_menu = Some("review");
                            }
                            // One of coop's status problems, as the Overview words it.
                            // "problem" alone stages a status read that timed out.
                            ("problem", "") => shell.shared().update(|w| {
                                w.notes.push(live::plain_problem("atlas-api", "coop status did not answer within 10 seconds. The window reads it again shortly."))
                            }),
                            ("problem", text) => shell.shared().update(|w| w.notes.push(live::plain_problem("soak", text))),
                            // "no-checks": the open fork's project names no checks, as coop's review says.
                            ("no-checks", _) => {
                                if let Some(ui::Landing::Fork { project, name }) = shell.landing.clone() {
                                    shell.shared().update(|w| {
                                        let Some(p) = w.projects.iter_mut().find(|p| p.name == project) else { return };
                                        p.checks.clear();
                                        if let Some(f) = p.forks.iter_mut().find(|f| f.name == name) {
                                            f.last_checks = None;
                                        }
                                    });
                                }
                                if let Some(r) = shell.review.as_mut().and_then(std::sync::Arc::get_mut) {
                                    r.checks = None;
                                    r.warnings.push(("No project checks are configured".into(), "The project has no checks, so a merge runs none.".into()));
                                }
                            }
                            // "offline": this Mac has no network connection.
                            ("offline", _) => shell.shared().update(|w| w.offline = true),
                            // "unread=<hours>": the needs that came in the last that many hours, five when no
                            // number follows, are unread, as after a night away from a live window.
                            ("unread", n) => {
                                let hours = n.parse::<f64>().unwrap_or(5.0);
                                shell.unread_after = Some(std::time::SystemTime::now() - Duration::from_secs_f64(hours * 3600.0));
                            }
                            // "disk=<GB>": this Mac's disk has that much free space, 4 GB when no number is given.
                            ("disk", n) => shell.shared().update(|w| {
                                w.free_disk = Some((n.parse::<f64>().unwrap_or(4.0) * 1e9) as u64);
                                w.checkout_storage = Some(model::CheckoutStorage { saved: 240_000_000, reclaimable: 5_600_000_000 });
                                w.needs.extend(model::low_disk_need(w.free_disk));
                            }),
                            // "stalled": the task of the last running agent that names one has not changed for three hours.
                            ("stalled", _) => shell.shared().update(|w| {
                                let runs = w.runs.clone();
                                for r in runs.iter().rev() {
                                    let Some(p) = w.projects.iter_mut().find(|p| p.name == r.project) else { continue };
                                    let mine = |t: &model::Task| if r.task.is_empty() { t.title == r.title } else { t.id == r.task };
                                    if let Some(t) = p.tasks.iter_mut().find(|t| mine(t)) {
                                        (t.state, t.more.standing) = (model::TaskState::InProgress, None);
                                        t.more.changed = Some(std::time::SystemTime::now() - std::time::Duration::from_secs(3 * 3600));
                                        return;
                                    }
                                }
                            }),
                            // "quiet": nothing runs or sends, and the first project's first Todo task waits until an
                            // hour from now, as a task coop holds back with not_before; "quiet=<label>"
                            // also gives that task the label.
                            ("quiet", label) => shell.shared().update(|w| {
                                w.runs.clear();
                                demo::no_sessions(w);
                                let Some(p) = w.projects.first_mut() else { return };
                                let at = std::time::SystemTime::now() + Duration::from_secs(3600);
                                if let Some(t) = p.tasks.iter_mut().find(|t| t.state == model::TaskState::Todo) {
                                    t.more.not_before = Some(at);
                                    t.waits = Some(format!("until {}", &model::clock(at)[..5]));
                                    if !label.is_empty() {
                                        t.more.labels.push(label.to_string());
                                    }
                                }
                                p.recount();
                            }),
                            // "conflict=<project>/<fork>": that fork's reviewed commits conflict
                            // with the project branch.
                            ("conflict", at) => {
                                let (project, fork) = at.split_once('/').unwrap_or((at, ""));
                                shell.shared().update(|w| {
                                    let Some(p) = w.projects.iter_mut().find(|p| p.name == project) else { return };
                                    if let Some(f) = p.forks.iter_mut().find(|f| f.name == fork) {
                                        (f.state, f.running, f.detached) = ("conflict".into(), false, false);
                                    }
                                });
                            }
                            // "changed=<project>/<fork>:<drift>": that fork changed after its review,
                            // as coop fork ls --json names the drift, with coop's line for it.
                            ("changed", at) => {
                                let (at, drift) = at.split_once(':').unwrap_or((at, "ahead"));
                                let (project, fork) = at.split_once('/').unwrap_or((at, ""));
                                shell.shared().update(|w| {
                                    let Some(p) = w.projects.iter_mut().find(|p| p.name == project) else { return };
                                    if let Some(f) = p.forks.iter_mut().find(|f| f.name == fork) {
                                        (f.state, f.running, f.detached, f.drift) = ("changed".into(), false, false, drift.into());
                                        f.drift_line = demo::drift_line(drift, fork);
                                    }
                                });
                            }
                            // "merge-dirty=<project>/<fork>:<exit>": a merge of that fork that coop
                            // refused, with that exit code, because the checkout has uncommitted changes.
                            // "checkout=<project>": Uncommitted changes for that project, over the open
                            // fork's page (after merge-dirty, the simulated files that stopped its merge).
                            ("checkout", project) => shell.open_checkout(project, cx),
                            // "checkout-failed=draft|commit": the open Uncommitted changes page after
                            // that action failed, with what a program printed.
                            #[cfg(feature = "shots")]
                            ("checkout-failed", what) => shell.stage_checkout_error(what == "draft"),
                            // "actions-jobs=<n>": the GitHub Actions jobs panel on Review with n simulated
                            // jobs (12 when no number follows), read from no GitHub.
                            ("actions-jobs", n) if mode == Mode::Demo => shell.stage_demo_jobs(n.parse().unwrap_or(12), cx),
                            // "merged=<project>/<fork>": that fork's merge has just finished, and
                            // its project's branch is open with what to do next.
                            ("merged", at) => {
                                let (project, fork) = at.split_once('/').unwrap_or((at, ""));
                                shell.shared().update(|w| demo::op_apply(w, model::OpKind::Merge, project, fork, &[]));
                                shell.after_merge(project, fork, cx);
                            }
                            ("merge-dirty", at) => {
                                let (at, exit) = at.split_once(':').unwrap_or((at, "3"));
                                let (project, fork) = at.split_once('/').unwrap_or((at, ""));
                                let op = {
                                    let world = shell.shared().world.lock().unwrap_or_else(|e| e.into_inner());
                                    demo::refused_merge(&world, project, fork, exit.parse().unwrap_or(3))
                                };
                                shell.stage_ended_run(project, fork, op);
                            }
                            // "host=<project>:build|approve|continue": the project's first todo
                            // task waits for the host, with that step still to do.
                            ("host", at) => {
                                let (project, step) = at.split_once(':').unwrap_or((at, "continue"));
                                shell.shared().update(|w| {
                                    let Some(p) = w.projects.iter_mut().find(|p| p.name == project) else { return };
                                    let reason = "The checks need Go 1.27 and a Postgres rule: build the box and approve the rules";
                                    if let Some(t) = p.tasks.iter_mut().find(|t| t.state == model::TaskState::Todo) {
                                        t.more.needs_host = Some(reason.into());
                                    }
                                    p.box_build = (step == "build").then(|| model::BoxBuild {
                                        reason: "The box Dockerfile changed since the box was built.".into(),
                                        command: ["coop", "build", "--egress", "filtered"].map(String::from).to_vec(),
                                        refused: false,
                                        approved: false,
                                    });
                                    let policy = p.policy.get_or_insert_with(Default::default);
                                    policy.pending = (step != "continue").then(model::Pending::default);
                                });
                            }
                            // The question before a fork starts in a project whose setup files
                            // are not committed.
                            ("ask-fork", project) => shell.stage_fork_ask(project),
                            // No project has a task yet, as right after a first setup.
                            ("empty", _) => shell.shared().update(|w| {
                                for p in w.projects.iter_mut() {
                                    (p.tasks, p.counts) = (Vec::new().into(), [0; 4]);
                                }
                            }),
                            // "no-needs": nothing waits for the person, for the empty Needs you page (demo):
                            // no needs, and every commit signed, so no signing need comes back.
                            ("no-needs", _) if mode == Mode::Demo => shell.shared().update(|w| {
                                w.needs.clear();
                                for b in w.projects.iter_mut().filter_map(|p| p.branch.as_mut()) {
                                    b.ahead.iter_mut().for_each(|c| c.signed = true);
                                }
                            }),
                            // "fresh": only the first project, just set up: no runs, boxes, forks, needs, commits or
                            // backlog, and one task, the setup task setup files. "fresh=open" also opens that task, as setup does.
                            ("fresh", how) => {
                                let title = model::setup_task()[3].clone();
                                let mut name = String::new();
                                shell.shared().update(|w| {
                                    w.projects.truncate(1);
                                    let Some(p) = w.projects.first_mut() else { return };
                                    let (tasks, counts) = live::tasks_from(&serde_json::json!({"tasks": [
                                        {"id": "2026-12-18-verify-this-project-in-the-coop-box", "title": title, "state": "todo"}
                                    ]}));
                                    (p.tasks, p.counts, p.forks, p.backlog) = (tasks.into(), counts, Vec::new(), Default::default());
                                    name = p.name.clone();
                                    w.runs.clear();
                                    w.needs.clear();
                                    w.shipped.clear();
                                    w.unlanded.clear();
                                    // No run, so no session on the network map, no box and no recorded run either.
                                    demo::no_sessions(w);
                                    w.boxes.clear();
                                    w.net.runs = Default::default();
                                    for e in Arc::make_mut(&mut w.net.log).iter_mut().chain(w.net.blocks.iter_mut()) {
                                        e.aside = true;
                                    }
                                });
                                if how == "open" {
                                    shell.open_filed = Some((name, title, std::time::Instant::now()));
                                }
                            }
                            // "labels=<n>": the tasks share n labels, one of them long, up to six on a card.
                            ("labels", n) => shell.shared().update(|w| {
                                let n = n.parse::<usize>().unwrap_or(40).max(2);
                                let words = ["api", "auth", "billing", "build", "cache", "cli", "docs", "export", "infra", "perf", "search", "ux"];
                                let name = |i: usize| match i {
                                    1 => "needs-design-review-before-anyone-starts".to_string(),
                                    i if i < words.len() => words[i].to_string(),
                                    i => format!("{}-{}", words[i % words.len()], i / words.len() + 1),
                                };
                                let tasks = w.projects.iter_mut().flat_map(|p| p.tasks.iter_mut());
                                for (k, t) in tasks.enumerate() {
                                    t.more.labels = (0..k % 7).map(|j| name((k * 5 + j * 11) % n)).collect();
                                    t.more.labels.sort();
                                    t.more.labels.dedup();
                                }
                            }),
                            // "bare=<project>": that project's tasks have no labels, and it has no releases.
                            ("bare", project) => shell.shared().update(|w| {
                                let Some(p) = w.projects.iter_mut().find(|p| p.name == project) else { return };
                                p.releases.clear();
                                p.tasks.iter_mut().for_each(|t| t.more.labels.clear());
                            }),
                            // "labels-menu=<typed>": the menu of every label open, with that in its filter.
                            ("labels-menu", typed) => {
                                shell.toggle_filter_menu("labels", window, cx);
                                shell.menu_filter.update(cx, |i, cx| i.set_text(typed, cx));
                            }
                            // "needs=<n>": copies of atlas-api's first need until it has n.
                            ("needs", n) => shell.shared().update(|w| {
                                let Some(first) = w.needs.iter().find(|x| x.project == "atlas-api").cloned() else { return };
                                let have = w.needs.iter().filter(|x| x.project == "atlas-api").count();
                                for i in have..n.parse::<usize>().unwrap_or(20) {
                                    w.needs.push(model::Need { title: format!("{} ({})", first.title, i + 1), ..first.clone() });
                                }
                            }),
                            // "builds": every simulated project's box needs a build.
                            ("builds", _) if mode == Mode::Demo => shell.shared().update(|w| {
                                let names: Vec<String> = w.projects.iter().map(|p| p.name.clone()).collect();
                                w.needs.extend(names.into_iter().map(|project| model::Need {
                                    kind: model::NeedKind::Build,
                                    title: "Project box needs a build".into(),
                                    project,
                                    detail: "The box image is older than its files.".into(),
                                    since: None,
                                    action: "Build box",
                                    argv: vec!["coop".into(), "build".into()],
                                    task: None,
                                    fork: None,
                                }));
                            }),
                            // "projects=<n>": copies of the simulated projects until there are n.
                            ("projects", n) => shell.shared().update(|w| {
                                let first = w.projects.len();
                                for i in (first..n.parse::<usize>().unwrap_or(30)).filter(|_| first > 0) {
                                    let mut p = w.projects[i % first].clone();
                                    (p.name, p.path) = (format!("{}-{i}", p.name), format!("{}-{i}", p.path));
                                    w.projects.push(p);
                                }
                            }),
                            // "switch=<typed>": the quick switcher open, with that in its filter.
                            ("switch", typed) => {
                                shell.toggle_switcher(window, cx);
                                shell.menu_filter.update(cx, |i, cx| i.set_text(typed, cx));
                            }
                            // "review-search=<typed>": that in the search above the Review page's list.
                            ("review-search", typed) => shell.review_search.update(cx, |i, cx| i.set_text(typed, cx)),
                            // "long-project": a copy of the first project with forks, under a 60-character name.
                            ("long-project", _) => shell.shared().update(|w| {
                                let Some(mut p) = w.projects.iter().find(|p| !p.forks.is_empty()).cloned() else { return };
                                p.name = "orbit-web-worktree-for-the-calendar-time-zone-rework-2026-q4".into();
                                p.path = format!("/tmp/{}", p.name);
                                w.projects.push(p);
                            }),
                            // "big-commits": every shipped commit changes +25814 −6815 lines, for the list row's width.
                            ("big-commits", _) => shell.shared().update(|w| {
                                for c in w.shipped.iter_mut().chain(w.history.iter_mut()) {
                                    (c.added, c.removed) = (25814, 6815);
                                }
                            }),
                            // "project-menu=<typed>": the New task form's project menu open, with that in its filter.
                            ("project-menu", typed) => {
                                shell.toggle_filter_menu("create-project", window, cx);
                                shell.menu_filter.update(cx, |i, cx| i.set_text(typed, cx));
                            }
                            // "queue-menu=<typed>": the New task form's subproject menu open, with that in its filter.
                            ("queue-menu", typed) => {
                                shell.toggle_filter_menu("create-queue", window, cx);
                                shell.menu_filter.update(cx, |i, cx| i.set_text(typed, cx));
                            }
                            // Two files a service of the project needs are not on this Mac.
                            ("missing", project) => shell.shared().update(|w| {
                                let Some(p) = w.projects.iter_mut().find(|p| p.name == project) else { return };
                                let policy = p.policy.get_or_insert_with(Default::default);
                                let file = |name: &str| ("keycloak".to_string(), format!("dev/certs/{name}"));
                                policy.missing_files = vec![file("tls.crt"), file("tls.key")];
                                let needs = live::missing_file_needs(project, policy);
                                w.needs.splice(0..0, needs);
                            }),
                            // A git worktree <project>-rollout, listed before its repository, whose own
                            // request for the repository's approved rules waits for approval.
                            ("worktree-wait", project) => {
                                shell.shared().update(|w| {
                                    let Some(main) = w.projects.iter().find(|p| p.name == project).cloned() else { return };
                                    let mut policy = main.policy.clone().unwrap_or_default();
                                    let add: Vec<model::Rule> =
                                        policy.rules.iter().map(|r| model::Rule { pending: true, ..r.clone() }).collect();
                                    policy.rules = add.clone();
                                    let reason = "Network rules are not approved yet.";
                                    policy.attention = format!("New runs need your approval. {reason}");
                                    policy.pending = Some(model::Pending {
                                        headline: "New runs need your approval".into(),
                                        reason: reason.into(),
                                        mode: "filtered".into(),
                                        requested_mode: "filtered".into(),
                                        add,
                                        ..Default::default()
                                    });
                                    let name = format!("{project}-rollout");
                                    w.needs.push(model::Need {
                                        kind: model::NeedKind::Approval,
                                        title: "New runs need your approval".into(),
                                        project: name.clone(),
                                        detail: reason.into(),
                                        since: None,
                                        action: "Review",
                                        argv: vec!["coop".into(), "approve".into()],
                                        task: None,
                                        fork: None,
                                    });
                                    let wt = model::Project {
                                        name,
                                        path: format!("{}-rollout", main.path),
                                        worktree_of: main.path.clone(),
                                        policy: Some(policy),
                                        loaded: true,
                                        ..Default::default()
                                    };
                                    let at = w.projects.iter().position(|p| p.name == project).unwrap_or(0);
                                    w.projects.insert(at, wt);
                                });
                                if shell.scope.project.as_deref() == Some(project) {
                                    shell.set_scope(Some(project.to_string()), None, cx);
                                }
                            }
                            // "long-queues=<project>": Root and six long subproject paths sharing a prefix.
                            ("long-queues", project) => shell.shared().update(|w| {
                                const LONG_QUEUES: [&str; 6] = [
                                    "gcp/blitz",
                                    "gcp/immersiveai",
                                    "va1",
                                    "va1/blitz-apps",
                                    "va1/immersive-apps-dev",
                                    "va1/immersive-apps-prod",
                                ];
                                let Some(p) = w.projects.iter_mut().find(|p| p.name == project) else { return };
                                p.queues = std::iter::once(".agent/tasks".to_string())
                                    .chain(LONG_QUEUES.iter().map(|q| format!("terraform/environments/{q}/.agent/tasks")))
                                    .map(|q| (q, true))
                                    .collect();
                            }),
                            // "fork-queue=<project>": the queue of a fork started with its own tasks folder.
                            ("fork-queue", project) => shell.shared().update(|w| {
                                let Some(p) = w.projects.iter_mut().find(|p| p.name == project) else { return };
                                let queue = ".agent/tmp/pr-preview-discard-history/tasks".to_string();
                                p.queues.push((queue.clone(), true));
                                p.queue_forks.insert(queue, vec!["polish-discard-history".into()]);
                            }),
                            // "net-loading=<project>": its network details not read yet, as while a record loads.
                            ("net-loading", project) => shell.demo.update(|w| {
                                w.net.sources.iter_mut().filter(|s| s.project == project).for_each(|s| s.aside = true);
                                w.net.unread.push(model::UnreadRecord { project: project.to_string(), run: "loading".into(), failed: false });
                            }),
                            // "unread-destination=<project>": one of its runs is refused a destination
                            // coop could not read.
                            ("unread-destination", project) => shell.demo.update(|w| demo::unread_destination(w, project)),
                            // "service-rules=<project>": its services have no network rules, so new runs wait.
                            ("service-rules", project) => shell.demo.update(|w| demo::services_need_rules(w, project)),
                            ("approval", project) => shell.open_approval(project, cx),
                            ("blocked", at) => {
                                let (project, host) = at.split_once(':').unwrap_or((at, ""));
                                shell.open_blocked(project, host, None, cx)
                            }
                            // The file-access review, as coop approve --case-exposure --json prints it.
                            ("approval-files", project) => {
                                shell.open_file_access(project, cx);
                                let doc = serde_json::json!({"version": 2, "project": project, "pending": true, "digest": "d1",
                                    "file_access": ["config/Credentials.production.json", "deploy/Secrets-Staging.env"],
                                    "file_access_display": ["config/Credentials.production.json", "deploy/Secrets-Staging.env"]});
                                // On a real project the panel keeps coop's own review.
                                if shell.mode == Mode::Demo {
                                    shell.approve = Some(approve::Session::simulated_files(project, doc));
                                }
                            }
                            // The panel as it is before coop approve has printed anything.
                            ("approval-wait", project) => {
                                shell.open_approval(project, cx);
                                shell.approve = Some(approve::Session::simulated(project, None));
                            }
                            // The panel while coop saves the yes.
                            ("approval-saving", project) => {
                                shell.open_approval(project, cx);
                                let doc = shell.approve.as_ref().and_then(|s| s.doc());
                                shell.approve = Some(approve::Session::simulated_saving(project, doc));
                            }
                            // The panel after coop refused the review it shows.
                            ("approval-refused", project) => {
                                shell.open_approval(project, cx);
                                let doc = shell.approve.as_ref().and_then(|s| s.doc());
                                shell.approve = Some(approve::Session::simulated_refused(project, doc, "✗ The review changed after it was shown, so nothing was approved."));
                            }
                            // The panel when coop failed before it printed any review.
                            ("approval-unread", project) => {
                                shell.open_approval(project, cx);
                                shell.approve = Some(approve::Session::simulated_refused(project, None, "coop approve --json failed."));
                            }
                            // A wide address range planted in the file, besides its other new rules.
                            ("approval-range", project) => {
                                shell.demo.update(|w| demo::planted_range(w, project));
                                shell.open_approval(project, cx);
                            }
                            // coop's offer to add the rules a project's services lack.
                            ("approval-rules", project) => {
                                shell.demo.update(|w| demo::services_need_rules(w, project));
                                shell.open_approval(project, cx);
                            }
                            // MCP servers and dependencies that changed since the last approval,
                            // waiting on the Network page, and open in the panel.
                            ("unapproved", project) => shell.demo.update(|w| demo::unapproved(w, project)),
                            // "signing=off" or "signing=key": the person's Git does not sign commits,
                            // and has no signing key or has one.
                            ("signing", how) => {
                                let signing = if how == "key" { model::Signing::Key } else { model::Signing::Never };
                                shell.demo.update(|w| demo::signing(w, signing));
                            }
                            ("approval-skills", project) => {
                                shell.open_approval(project, cx);
                                let doc = serde_json::json!({"version": 2, "project": project, "pending": false,
                                    "host_files": {"personal_kind":"skills","digest":"demo-skills","changes":[
                                        {"path":"skills/verify/SKILL.md","path_display":"skills/verify/SKILL.md","operation":"create",
                                         "trigger":"Personal skills for Codex sessions in this project.",
                                         "origin":"Codex account work","diff":[{"kind":"add","text":"# Verify a ledger entry"},
                                             {"kind":"add","text":"Check both sides of each transfer."}]}]}});
                                shell.approve = Some(approve::Session::simulated(project, Some(doc)));
                            }
                            ("approval-personal", project) => {
                                shell.open_approval(project, cx);
                                let doc = serde_json::json!({"version": 2, "project": project, "pending": false,
                                    "host_files": {"personal_kind":"settings","digest":"demo-settings","changes":[
                                        {"path":"home/config/config.json","path_display":"home/config/config.json","operation":"modify","mode":"0600",
                                         "origin":"antigravity editor sessions (all accounts)","location":"/Users/sam/.config/coop/agents/antigravity/config.json",
                                         "diff":[{"kind":"note","text":"Plugins, MCP servers"},{"kind":"context","text":"{"},
                                             {"kind":"remove","text":"  \"plugins\": {}"},{"kind":"add","text":"  \"plugins\": {"},
                                             {"kind":"add","text":"    \"swarm\": { \"enabled\": true }"},{"kind":"add","text":"  },"},
                                             {"kind":"add","text":"  \"mcpServers\": {"},{"kind":"add","text":"    \"ledger\": { \"command\": \"npx\", \"args\": [\"-y\", \"@acme/ledger-mcp\"], \"token\": \"••••••\" }"},
                                             {"kind":"add","text":"  }"},{"kind":"context","text":"}"}]}]}});
                                shell.approve = Some(approve::Session::simulated(project, Some(doc)));
                            }
                            // A task update that needs approval before review.
                            ("approval-setup", project) => {
                                shell.open_approval(project, cx);
                                let doc = serde_json::json!({"version": 2, "project": project, "pending": false,
                                    "host_files": {"setup":true, "digest":"demo", "changes":[
                                        {"path":".githooks","path_display":".githooks","operation":"enable","origin":"coop init",
                                         "trigger":"Git can run these hooks in every worktree on this computer.",
                                         "diff":[{"kind":"add","text":"core.hooksPath = .githooks"},
                                                 {"kind":"note","text":"Executable \".githooks/pre-push\""}]}]}});
                                shell.approve = Some(approve::Session::simulated(project, Some(doc)));
                            }
                            (action @ ("approval-worker" | "approval-local" | "approval-session"), project) => {
                                shell.open_approval(project, cx);
                                let doc = serde_json::json!({"version": 2, "project": project, "pending": false,
                                    "host_files": {"rebase_fork": if action == "approval-worker" { "formatting" } else { "" }, "session_update":action == "approval-session", "worker_task":if action == "approval-session" { "" } else { "format-staged-files" }, "digest":"demo", "changes":[
                                        {"path":".claude/hooks/format.sh","path_display":".claude/hooks/format.sh","operation":"create","mode":"0755",
                                         "origin":"2e39a862e9dadff250ebc1bdb0f0ad7519fb8481 to 78243e8ddff96073385d2b38a1b7ce86648ce2a5",
                                         "diff":[{"kind":"add","text":"#!/bin/sh"},{"kind":"add","text":"exec make format"}]}]}});
                                shell.approve = Some(approve::Session::simulated(project, Some(doc)));
                            }
                            // Everything that can wait at once: a removed secret and three groups of files.
                            ("approval-all", project) => {
                                shell.open_approval(project, cx);
                                let file = |kind: &str, origin: &str, path: &str, rows: &[&str]| serde_json::json!({"personal_kind":kind,"digest":path,"changes":[
                                    {"path":path,"path_display":path,"operation":"create","mode":"0600","origin":origin,"location":"/Users/sam/.config/coop/agents/x",
                                     "diff":rows.iter().map(|t| serde_json::json!({"kind":"add","text":t})).collect::<Vec<_>>()}]});
                                let doc = serde_json::json!({"version": 2, "project": project, "pending": true, "digest": "demo",
                                    "approved": {"mode":"filtered","rules":[],"secrets":{"STAGING_KEY":["GET https://staging.acme.dev/"]}},
                                    "approve": {"mode":"filtered","rules":[]},
                                    "host_files": file("settings", "antigravity editor sessions (all accounts)", "home/config/config.json", &["{", "  \"plugins\": { \"swarm\": { \"enabled\": true } }", "}"]),
                                    "more_host_files": [
                                        file("settings", "claude editor sessions (all accounts)", "home/settings.json", &["{", "  \"theme\": \"dark\"", "}"]),
                                        file("plugins", "claude editor sessions (all accounts)", "home/plugins/marketplaces/acme/ledger-tools/commands/reconcile.md", &["Compare both sides of each transfer."])]});
                                shell.approve = Some(approve::Session::simulated(project, Some(doc)));
                            }
                            ("approval-roles", project) => {
                                shell.open_approval(project, cx);
                                let doc = serde_json::json!({"version": 2, "project": project, "pending": false,
                                    "host_files": {"personal_kind":"roles","digest":"demo-roles","changes":[
                                        {"path":"agents/reviewer.toml","path_display":"agents/reviewer.toml","operation":"create",
                                         "trigger":"Personal role for future Codex sessions in this project.",
                                         "origin":"Codex account work","diff":[{"kind":"add","text":"name = 'reviewer'"},
                                             {"kind":"add","text":"description = 'Review changes to the ledger'"}]}]}});
                                shell.approve = Some(approve::Session::simulated(project, Some(doc)));
                            }
                            ("approval-accounts", project) => {
                                shell.open_approval(project, cx);
                                let doc = serde_json::json!({"version": 2, "project": project, "pending": true, "digest": "demo",
                                    "project_accounts":{"requests":[{"source":"loop signoff","provider":"codex","account":"work"},
                                        {"source":"preset team","provider":"claude","account":"review"}]}});
                                shell.approve = Some(approve::Session::simulated(project, Some(doc)));
                            }
                            ("approval-folders", project) => {
                                shell.open_approval(project, cx);
                                let doc = serde_json::json!({"version": 2, "project": project, "pending": true, "digest": "demo",
                                    "private_folders": {"display": ["Share  build", "Keep private  build/cache", "Keep private  node_modules"]}});
                                shell.approve = Some(approve::Session::simulated(project, Some(doc)));
                            }
                            ("approval-mcp", project) => {
                                shell.demo.update(|w| demo::unapproved(w, project));
                                shell.open_approval(project, cx);
                            }
                            // "host-files=<project>": a box proposes changes to the files Claude Code
                            // runs on this computer; they wait in Needs you and on the Network page.
                            ("host-files", project) => shell.demo.update(|w| demo::host_files(w, project)),
                            // "approval-host-files=<project>[+<y>]": the same, open in the panel,
                            // scrolled down by <y> points.
                            ("approval-host-files", at) => {
                                let (project, y) = at.split_once('+').unwrap_or((at, "0"));
                                shell.demo.update(|w| demo::host_files(w, project));
                                shell.open_approval(project, cx);
                                shell.scroll("approval-body").handle.set_offset(gpui::point(gpui::px(0.), gpui::px(-y.parse::<f32>().unwrap_or(0.))));
                            }
                            // "approval-fork=<project>:<fork>": a fork's own request, as its
                            // refused box's Review access button opens it.
                            ("approval-fork", at) => {
                                let (project, fork) = at.split_once(':').unwrap_or((at, ""));
                                let dirs = shell.shared().world.lock().ok().and_then(|w| {
                                    let p = w.project(project)?;
                                    Some((p.path.clone(), p.forks.iter().find(|f| f.name == fork)?.path.clone()))
                                });
                                if let Some((origin, dir)) = dirs {
                                    shell.run_coop_fix(&origin, &dir, &["coop".into(), "approve".into()], cx);
                                }
                            }
                            // A box.ssh host whose host keys coop reads after the yes: the review,
                            // and with "approval-ssh-keys" the keys read after Approve, to trust.
                            (hook @ ("approval-ssh" | "approval-ssh-keys"), project) => {
                                shell.open_approval(project, cx);
                                let doc = shell.shared().world.lock().ok().map(|w| demo::ssh_approval_json(&w, project));
                                let session = approve::Session::simulated_with_keys(project, doc, Some(demo::ssh_host_keys_json(project)));
                                if hook == "approval-ssh-keys" {
                                    session.answer(true);
                                }
                                shell.approve = Some(session);
                            }
                            // "services=<project>": Start services on a project whose services are
                            // stopped, its review open beside the page on coop up's first question;
                            // "services-files" after a yes to the volumes, "services-started" after both,
                            // its start in the console.
                            (hook @ ("services" | "services-files" | "services-started"), project) => {
                                shell.demo.update(|w| demo::services(w, project, false));
                                shell.set_scope(Some(project.to_string()), None, cx);
                                shell.page = ui::Page::Boxes;
                                let dir = shell.project_path(project).unwrap_or_default();
                                shell.services(project, &dir, ui::ServiceAction::Start, cx);
                                if hook != "services" {
                                    shell.answer_services(true, cx);
                                }
                                if hook == "services-started" {
                                    shell.answer_services(true, cx);
                                }
                            }
                            // "serve=<project>": Start dev server on a project with a serve.command,
                            // its review open on the secret files; "serve-restart" after a yes to them,
                            // on the restart of a uses: dependency; "serve-started" after both.
                            (hook @ ("serve" | "serve-restart" | "serve-started"), project) => {
                                shell.demo.update(|w| {
                                    if let Some(p) = w.projects.iter_mut().find(|p| p.name == project) {
                                        p.dev_server = true;
                                    }
                                });
                                shell.set_scope(Some(project.to_string()), None, cx);
                                shell.page = ui::Page::Boxes;
                                let dir = shell.project_path(project).unwrap_or_default();
                                shell.services(project, &dir, ui::ServiceAction::Serve, cx);
                                let answers = match hook {
                                    "serve-restart" => 1,
                                    "serve-started" => 2,
                                    _ => 0,
                                };
                                for _ in 0..answers {
                                    shell.answer_services(true, cx);
                                }
                            }
                            // "serve-uses=<project>": a dev server's review that also starts two approved
                            // uses: dependencies first; "serve-downloading" while coop reads a review
                            // that downloads a service image.
                            (hook @ ("serve-uses" | "serve-downloading"), project) => {
                                shell.set_scope(Some(project.to_string()), None, cx);
                                shell.page = ui::Page::Boxes;
                                shell.start_review = Some(if hook == "serve-uses" {
                                    start::Session::simulated(project, demo::serve_uses_review_json(&shell.shared().world.lock().unwrap_or_else(|e| e.into_inner()), project), Some(false))
                                } else {
                                    start::Session::simulated_reading(project, "Downloading postgres:18 for service postgres…", Some(false))
                                });
                            }
                            // "preview=<project>[:<fork>]": Start preview pressed on the page shown, its
                            // review beside it; "preview-starting" approved, before its box serves;
                            // "preview-running" with its box serving two addresses; "preview-failed"
                            // after a start that failed, its last lines in the console.
                            (hook @ ("preview" | "preview-starting" | "preview-running" | "preview-failed"), at) => {
                                let (project, fork) = match at.split_once(':') {
                                    Some((project, fork)) => (project, Some(fork)),
                                    None => (at, None),
                                };
                                match hook {
                                    "preview" => shell.start_preview(project, fork, cx),
                                    "preview-running" => shell.demo.update(|w| demo::serve(w, project, fork, true)),
                                    _ => {
                                        let dir = shell.shared().world.lock().ok().and_then(|w| views::preview::folder(&w, project, fork)).unwrap_or_default();
                                        let (said, exit) = if hook == "preview-starting" {
                                            (&["Dev server", "  npm run dev -- --host 0.0.0.0", ""][..], None)
                                        } else {
                                            (&["Dev server", "  npm run dev -- --host 0.0.0.0", "", "> vite --host 0.0.0.0", "error when starting dev server:", "Error: Cannot find module 'vite'"][..], Some(1))
                                        };
                                        shell.consoles.push(ui::Console::staged(&start::console_label(project, fork), &dir, said, exit));
                                    }
                                }
                            }
                            // "services-refused=<project>": coop refused the approved start because the
                            // review changed: the panel says so in the app's words, with Review again.
                            ("services-refused", project) => {
                                shell.set_scope(Some(project.to_string()), None, cx);
                                shell.page = ui::Page::Boxes;
                                let session = start::Session::simulated(project, demo::services_review_json(project), None);
                                let said = ["✗ Services were not started", "", "  The services review changed since it was shown.", "", "  Review it again: coop up --json"];
                                session.refused(&said.map(String::from));
                                shell.start_review = Some(session);
                            }
                            // "services-in=<project>:<folder>": Start services with the coop on the PATH,
                            // run in that folder, such as a stand-in that prints a dependency's start.
                            ("services-in", at) => {
                                let (project, dir) = at.split_once(':').unwrap_or((at, ""));
                                shell.set_scope(Some(project.to_string()), None, cx);
                                if let Some(console) = shell.start_console(&format!("Services · {project}"), dir, &model::words("coop up"), false, cx) {
                                    shell.show_console(console, cx);
                                }
                            }
                            // A review coop answers only at a terminal: a path JSON cannot carry,
                            // in coop's words (net_approve_json.go, notUTF8).
                            ("approval-terminal", project) => {
                                shell.open_approval(project, cx);
                                let mut doc = shell.approve.as_ref().and_then(|s| s.doc()).unwrap_or_else(|| serde_json::json!({"pending": true}));
                                doc["needs_terminal"] = "The path \"/work/caf\\xe9\" is not valid UTF-8, so JSON cannot carry it exactly.".into();
                                shell.approve = Some(approve::Session::simulated(project, Some(doc)));
                            }
                            // "stuck=<title part>": that task is held by a session that has ended.
                            ("stuck", title) => shell.shared().update(|w| {
                                if let Some(t) = w.projects.iter_mut().flat_map(|p| p.tasks.iter_mut()).find(|t| t.title.contains(title)) {
                                    t.worker = None;
                                    let since = Some(std::time::SystemTime::now() - std::time::Duration::from_secs(40 * 60));
                                    t.more.standing = Some(model::Standing { section: "stopped".into(), reason: "claim_ended".into(), since, ..Default::default() });
                                }
                            }),
                            ("new", _) => shell.start_task(window, cx),
                            // "opening=<title>": the panel of a task just made, before it is listed;
                            // "opening-late=<title>": that panel after the wait ran out.
                            (stage @ ("opening" | "opening-late"), title) => {
                                let late = stage == "opening-late";
                                let asked = if late { 0.0 } else { model::now() };
                                shell.open_when_listed = Some(("atlas-api".into(), "not-listed-yet".into(), asked));
                                (shell.opening_title, shell.opening_late) = (title.to_string(), late);
                            }
                            ("open", title) => shell.open_task_titled(title, cx),
                            // "task-page" after "open=<title>": the board hidden and the task's file in its
                            // place; "task-page=plan", "log", "state" or "decision" picks the file.
                            ("task-page", file) => {
                                shell.task_wide = true;
                                shell.task_file = model::TaskFile::ALL.into_iter().find(|f| f.label().eq_ignore_ascii_case(file)).unwrap_or_default();
                            }
                            // "folder=<path>": a real task folder's files in the panel, to see how they read.
                            ("folder", path) => shell.show_task_folder(path, cx),
                            ("attach", list) => shell.attach(list.split(';').map(std::path::PathBuf::from).collect(), cx),
                            // "tag=<file>;<file>": files tagged in the open task's message box.
                            ("tag", list) => shell.attach_to_message(list.split(';').map(std::path::PathBuf::from).collect(), cx),
                            // "run-as=<agent>:<model>": a cheap agent for a check against a real project.
                            ("run-as", spec) => shell.run_as_for_check(spec),
                            // "search=<text>": the board narrowed to the cards that match.
                            ("search", text) => shell.task_search.update(cx, |i, cx| i.set_text(text, cx)),
                            ("title", text) => shell.create_inputs[0].update(cx, |i, cx| i.set_text(text, cx)),
                            ("context", text) => shell.create_inputs[1].update(cx, |i, cx| i.set_text(text, cx)),
                            // "described": Context, Acceptance and Approach written, so the form files the task as it is.
                            ("described", _) => {
                                for (at, text) in ["It fails for an empty list.", "An empty list returns no rows.", "Check the length first."].iter().enumerate() {
                                    shell.create_inputs[at + 1].update(cx, |i, cx| i.set_text(text, cx));
                                }
                            }
                            // "details": the form's Details fold open.
                            ("details", _) => shell.create_details = true,
                            ("subtask", text) => shell.create_subtasks.push(text.to_string()),
                            ("typing", text) => shell.subtask_input.update(cx, |i, cx| i.set_text(text, cx)),
                            ("create", _) => shell.create_task(cx),
                            // The form's other button: file the task and have an agent describe it.
                            // "idea": the form saves to the backlog instead of the queue.
                            ("idea", _) => shell.create_backlog = true,
                            ("investigate", _) => shell.create_and_investigate(cx),
                            ("create-menu", _) => shell.toggle_run_menu("create", "", cx),
                            // The open form left unsaved: it becomes a draft's card.
                            ("hide", _) => shell.hide_create(cx),
                            // "discard-form": the form's Discard draft pressed; "discard-draft=<n>": a draft card's ×.
                            ("discard-form", _) => shell.ask_discard_create(cx),
                            ("discard-draft", n) => shell.ask_discard_draft(n.parse().unwrap_or(0), cx),
                            ("activity", how) => shell.open_activity(how == "hosts", false, cx),
                            ("lightbox", n) => {
                                let shots = shell.docs.as_ref().map(|d| d.shots.clone()).unwrap_or_default();
                                shell.open_lightbox(shots, n.parse().unwrap_or(0), cx);
                            }
                            // The viewer on the files named, then "compare" and "zoom=<times>" for a shot.
                            // The sidebar's update row: "update=offered" or "update=ready".
                            ("update", how) => {
                                let ready = how == "ready";
                                shell.update_status = Some(updater::Status { checks: true, downloads: true, offered: !ready, ready, last_check: None });
                            }
                            // A toast: "warn=<text>" a failure, "say=<text>" a success.
                            ("warn", text) => shell.warn(text.to_string(), cx),
                            ("say", text) => shell.say(text.to_string(), cx),
                            // A box drawn on the open picture, waiting for its comment; "note=fork" as
                            // on a fork's pictures, where the comment goes to the review; "note=ready"
                            // takes comments with no box drawn yet, for a click on a change.
                            ("note", how) => {
                                if let Some(view) = shell.lightbox.as_mut() {
                                    if how == "fork" {
                                        view.about = Some((true, "atlas-api".into(), "quota".into()));
                                    }
                                    // "note=sent": the comment is written and added to the project's message.
                                    let task = if how == "sent" { String::new() } else { "x".to_string() };
                                    view.about.get_or_insert((false, "atlas-api".into(), task));
                                    if how != "ready" {
                                        view.noting = true;
                                        view.mark = Some((300.0, 200.0, 900.0, 520.0));
                                    }
                                }
                                if how == "sent" {
                                    if let Some(view) = shell.lightbox.as_mut() {
                                        view.about = Some((false, "atlas-api".into(), String::new()));
                                        view.task = Some("export-page".into());
                                    }
                                    shell.shot_input.update(cx, |i, cx| i.set_text("Make these numbers line up.", cx));
                                    shell.send_shot_note(cx);
                                    shell.close_lightbox(cx);
                                }
                            }
                            ("shots", list) => shell.open_lightbox(list.split(';').map(String::from).collect(), 0, cx),
                            ("compare", _) => shell.lightbox_compare(cx),
                            ("swipe", _) => shell.lightbox_swipe(true, cx),
                            // One of the run bar's menus, open: agent, model or options.
                            ("run-menu", which) => {
                                let menu = match which {
                                    "model" => "model",
                                    "options" => "options",
                                    "push" => "push",
                                    _ => "agent",
                                };
                                shell.toggle_run_menu(menu, "", cx);
                            }
                            // The comparison is made here and now, then the view goes to change n.
                            ("change", n) => {
                                let steps: usize = n.parse().unwrap_or(1);
                                if let Some(view) = shell.lightbox.as_mut()
                                    && let Some((a, b)) = view.pair() {
                                        view.diff = Some(views::lightbox::Diff { result: Some(views::lightbox::compare(&a, &b)), a, b });
                                    }
                                // After a frame, so the view knows its pane's size.
                                cx.spawn(async move |this, cx| {
                                    cx.background_executor().timer(Duration::from_millis(700)).await;
                                    let _ = this.update(cx, |shell, cx| {
                                        if let Some(view) = shell.lightbox.as_mut() {
                                            (0..steps).for_each(|_| view.go_change(1, 2.0));
                                        }
                                        cx.notify();
                                    });
                                })
                                .detach();
                            }
                            // The open task with the artifacts named.
                            ("files", list) => {
                                if let Some(docs) = shell.docs.as_mut() {
                                    docs.files = list.split(';').map(model::Artifact::read).collect();
                                }
                            }
                            // A fork's Summary with the pictures named.
                            ("fork-shots", list) => shell.fork_shots = list.split(';').map(String::from).collect(),
                            ("zoom", by) => shell.lightbox_zoom(by.parse().unwrap_or(2.0), cx),
                            // "answer=<file>": the file's text goes into a blocked task's answer field.
                            ("answer", file) => shell.use_as_answer(&std::fs::read_to_string(file).unwrap_or_default(), window, cx),
                            ("answer-send", _) if mode == Mode::Demo => shell.send_answer(cx),
                            // "net-off=<project>": that project's approved networking is off.
                            ("net-off", project) if mode == Mode::Demo => shell.shared().update(|w| {
                                if let Some(p) = w.projects.iter_mut().find(|p| p.name == project) {
                                    p.policy.get_or_insert_with(Default::default).mode = "offline".into();
                                }
                            }),
                            // "same-question": the first two waiting tasks ask the same thing for the same reason.
                            ("same-question", _) if mode == Mode::Demo => shell.shared().update(|w| {
                                let Some(first) = w.needs.iter().find(|n| n.kind == model::NeedKind::Decision).cloned() else { return };
                                for id in w.projects.iter().filter(|p| p.name == first.project).flat_map(|p| p.tasks.iter()).filter(|t| Some(&t.id) != first.task.as_ref()).map(|t| t.id.clone()).take(1).collect::<Vec<_>>() {
                                    w.needs.push(model::Need { task: Some(id), ..first.clone() });
                                }
                                let titles: Vec<(String, String)> = w.projects.iter().flat_map(|p| p.tasks.iter().map(|t| (t.id.clone(), t.title.clone()))).collect();
                                live::tell_apart(&mut w.needs, |n| titles.iter().find(|t| Some(&t.0) == n.task.as_ref()).map(|t| t.1.clone()));
                            }),
                            // The open answer while coop takes it, held until the window closes.
                            ("answer-sending", _) => shell.sending = true,
                            // "answer-refused=<reason>": coop's refusal of the open answer, which stays.
                            ("answer-refused", why) => shell.stage_answer_refused(if why.is_empty() { "decision.md no longer asks question 1 as it did" } else { why }),
                            ("label", typed) => {
                                shell.label_input.update(cx, |i, cx| i.set_text(typed, cx));
                                let focus = gpui::Focusable::focus_handle(shell.label_input.read(cx), cx);
                                window.focus(&focus, cx);
                            }
                            _ => {}
                        }
                    }
                    cx.notify();
                });
                cx.background_executor().timer(Duration::from_millis(600)).await;
            }
            // An invisible window draws no frames on its own. Draw one to start
            // the image loads, then draw the frame that is captured.
            let any: gpui::AnyWindowHandle = window.into();
            let _ = cx.update_window(any, |_, window, cx| window.draw(cx).clear(cx));
            cx.background_executor().timer(Duration::from_millis(400)).await;
            // "pull=<folder>" or "fetch=<folder>" in COOP_GUI_TASKS: the push menu's Pull or Fetch, for
            // real, in that folder, which should be a scratch clone. The shot shows its toast.
            // A release build has no screenshot mode, so it never runs git from an environment value.
            #[cfg(feature = "shots")]
            if let Some((pull, dir)) = std::env::var("COOP_GUI_TASKS").ok().and_then(|v| {
                v.split(',').find_map(|k| {
                    let pull = k.strip_prefix("pull=").map(|d| (true, d.to_string()));
                    pull.or_else(|| k.strip_prefix("fetch=").map(|d| (false, d.to_string())))
                })
            }) {
                let name = std::path::Path::new(&dir).file_name().map(|n| n.to_string_lossy().into_owned()).unwrap_or_default();
                let _ = window.update(cx, |shell, _, cx| shell.sync_branch_in(dir, name, pull, cx));
                cx.background_executor().timer(Duration::from_millis(2500)).await;
                let _ = cx.update_window(any, |_, window, cx| window.draw(cx).clear(cx));
            }
            // Pinned task titles use the previous frame's measurements. Settle them
            // before the first scripted pointer event in this invisible window.
            if std::env::var_os("COOP_GUI_TASKS").is_some() {
                let _ = cx.update_window(any, |_, window, cx| window.draw(cx).clear(cx));
            }
            // "hover=<x>x<y>" in COOP_GUI_TASKS: the pointer rests there long enough for a tooltip.
            if let Some((x, y)) = std::env::var("COOP_GUI_TASKS").ok().and_then(|v| v.split(',').find_map(|k| k.strip_prefix("hover=").and_then(|at| at.split_once('x')).and_then(|(x, y)| Some((x.parse::<f32>().ok()?, y.parse::<f32>().ok()?))))) {
                let _ = cx.update_window(any, |_, window, cx| {
                    window.dispatch_event(gpui::PlatformInput::MouseMove(gpui::MouseMoveEvent { position: gpui::point(gpui::px(x), gpui::px(y)), pressed_button: None, modifiers: Default::default() }), cx);
                });
                cx.background_executor().timer(Duration::from_millis(900)).await;
            }
            // Apply pointer events in order so a shot can scroll a diff after opening it.
            let steps = std::env::var("COOP_GUI_TASKS").unwrap_or_default();
            for step in steps.split(',') {
                let Some((kind, at)) = step.split_once('=') else { continue };
                if kind == "wheel" {
                    let mut at = at.split('x').map(|n| n.parse::<f32>().ok());
                    let (Some(Some(x)), Some(Some(y)), Some(Some(dy))) = (at.next(), at.next(), at.next()) else { continue };
                    // An optional fourth number turns the wheel sideways as well.
                    let dx = at.next().flatten().unwrap_or(0.);
                    let _ = cx.update_window(any, |_, window, cx| {
                        let delta = gpui::ScrollDelta::Pixels(gpui::point(gpui::px(dx), gpui::px(dy)));
                        let position = gpui::point(gpui::px(x), gpui::px(y));
                        window.dispatch_event(gpui::PlatformInput::Scroll(gpui::ScrollEvent { position, delta, ..Default::default() }), cx);
                        // A frame at the new place, so a click after it finds what is drawn there now.
                        window.draw(cx).clear(cx);
                    });
                    cx.background_executor().timer(Duration::from_millis(400)).await;
                    continue;
                }
                // Exercise inline editors in the hidden demo between clicks.
                if mode == Mode::Demo && kind == "type" {
                    let _ = cx.update_window(any, |_, window, cx| {
                        for c in at.chars() {
                            window.dispatch_keystroke(gpui::Keystroke {
                                modifiers: gpui::Modifiers::default(), key: c.to_lowercase().to_string(), key_char: Some(c.to_string()),
                            }, cx);
                        }
                        window.draw(cx).clear(cx);
                    });
                    continue;
                }
                // A hover after other steps rests the pointer there again, over what those steps opened.
                if kind == "hover" && steps.split(',').next() != Some(step) {
                    let Some((Ok(x), Ok(y))) = at.split_once('x').map(|(x, y)| (x.parse::<f32>(), y.parse::<f32>())) else { continue };
                    let _ = cx.update_window(any, |_, window, cx| {
                        // Drawn first, so the pointer lands on what a timer opened since the last frame.
                        window.draw(cx).clear(cx);
                        window.dispatch_event(gpui::PlatformInput::MouseMove(gpui::MouseMoveEvent { position: gpui::point(gpui::px(x), gpui::px(y)), pressed_button: None, modifiers: Default::default() }), cx);
                    });
                    cx.background_executor().timer(Duration::from_millis(900)).await;
                    continue;
                }
                // "file-over=<x>x<y>": a file from Finder is held there, not let go, as the system
                // reports a real drag over the window; a later step moves the pointer on.
                if mode == Mode::Demo && kind == "file-over" {
                    let Some((Ok(x), Ok(y))) = at.split_once('x').map(|(x, y)| (x.parse::<f32>(), y.parse::<f32>())) else { continue };
                    let paths = gpui::ExternalPaths(vec![std::path::PathBuf::from("/tmp/screenshot.png")].into());
                    let _ = cx.update_window(any, |_, window, cx| {
                        let position = gpui::point(gpui::px(x), gpui::px(y));
                        window.dispatch_event(gpui::PlatformInput::FileDrop(gpui::FileDropEvent::Entered { position, paths }), cx);
                        window.draw(cx).clear(cx);
                    });
                    cx.background_executor().timer(Duration::from_millis(400)).await;
                    continue;
                }
                // "drafting=on": the open Uncommitted changes is writing a commit message, in its
                // place among the clicks (a click that changes the staged files ends a draft).
                if mode == Mode::Demo && kind == "drafting" {
                    let _ = window.update(cx, |shell, _, cx| {
                        if let Some(r) = shell.checkout.as_mut() {
                            r.show_drafting();
                        }
                        cx.notify();
                    });
                    let _ = cx.update_window(any, |_, window, cx| window.draw(cx).clear(cx));
                    continue;
                }
                // "updates=<checks>" stands in for the updater the demo lacks, so the open Settings
                // sheet shows its update options: "off" (no checks), "checks" (checks, no downloads)
                // or "on" (both).
                if mode == Mode::Demo && kind == "updates" {
                    let (checks, downloads) = (at != "off", at == "on");
                    let _ = window.update(cx, |shell, _, cx| {
                        // An offer that `update=` staged stays offered.
                        let (offered, ready) = shell.update_status.map_or((false, false), |s| (s.offered, s.ready));
                        shell.update_status = Some(updater::Status { checks, downloads, offered, ready, last_check: None });
                        cx.notify();
                    });
                    let _ = cx.update_window(any, |_, window, cx| window.draw(cx).clear(cx));
                    continue;
                }
                // "key=<name>" presses one key and lets it go, as a hand does: "tab", "shift-tab",
                // "escape", "enter", "up", "down", "settings" (Command-comma: a comma would end the step),
                // or a shortcut for a daily action: "cmd-n", "cmd-shift-n", "cmd-f", "cmd-p", "cmd-r", "cmd-w", "cmd-/",
                // "cmd-enter", "cmd-up" and "cmd-down" (the viewer's changes). Tab lights the focus ring for a picture.
                if mode == Mode::Demo && kind == "key" {
                    let keys = [
                        "tab", "shift-tab", "escape", "enter", "up", "down", "settings", "cmd-n", "cmd-shift-n", "cmd-f", "cmd-p", "cmd-r",
                        "cmd-w", "cmd-/", "cmd-enter", "cmd-up", "cmd-down", "ctrl-tab", "ctrl-shift-tab", "left", "right", "home", "end",
                    ];
                    let Some(name) = keys.into_iter().find(|k| *k == at) else { continue };
                    let Ok(keystroke) = gpui::Keystroke::parse(if name == "settings" { "cmd-," } else { name }) else { continue };
                    let _ = cx.update_window(any, |_, window, cx| {
                        window.dispatch_event(gpui::PlatformInput::KeyDown(gpui::KeyDownEvent { keystroke: keystroke.clone(), is_held: false, prefer_character_input: false }), cx);
                        window.dispatch_event(gpui::PlatformInput::KeyUp(gpui::KeyUpEvent { keystroke }), cx);
                        window.draw(cx).clear(cx);
                    });
                    cx.background_executor().timer(Duration::from_millis(100)).await;
                    continue;
                }
                let mut modifiers = gpui::Modifiers::default();
                let button = match kind {
                    "click" => gpui::MouseButton::Left,
                    "right-click" => gpui::MouseButton::Right,
                    "cmd-click" => { modifiers.platform = true; gpui::MouseButton::Left }
                    "shift-click" => { modifiers.shift = true; gpui::MouseButton::Left }
                    _ => continue,
                };
                let Some((x, y)) = at.split_once('x') else { continue };
                let (Ok(x), Ok(y)) = (x.parse::<f32>(), y.parse::<f32>()) else { continue };
                let at = gpui::point(gpui::px(x), gpui::px(y));
                let _ = cx.update_window(any, |_, window, cx| {
                    window.dispatch_event(gpui::PlatformInput::MouseMove(gpui::MouseMoveEvent { position: at, pressed_button: None, modifiers }), cx);
                    window.dispatch_event(gpui::PlatformInput::MouseDown(gpui::MouseDownEvent { button, position: at, modifiers, click_count: 1, first_mouse: false }), cx);
                });
                // As a hand does it: the button comes up a moment after it went down, with a frame between.
                cx.background_executor().timer(Duration::from_millis(40)).await;
                let _ = cx.update_window(any, |_, window, cx| {
                    window.dispatch_event(gpui::PlatformInput::MouseUp(gpui::MouseUpEvent { button, position: at, modifiers, click_count: 1 }), cx);
                });
                cx.background_executor().timer(Duration::from_millis(std::env::var("COOP_GUI_CLICK_WAIT").ok().and_then(|v| v.parse().ok()).unwrap_or(500))).await;
                let _ = cx.update_window(any, |_, window, cx| window.draw(cx).clear(cx));
            }
            // "wait=<seconds>" in COOP_GUI_TASKS: what the keys before it started goes on that long
            // before the shot, as a simulated agent's reply does. --shot-after ends before them.
            if let Some(secs) = std::env::var("COOP_GUI_TASKS").ok().and_then(|v| v.split(',').find_map(|k| k.strip_prefix("wait=").and_then(|s| s.parse::<f32>().ok()))) {
                cx.background_executor().timer(Duration::from_secs_f32(secs.clamp(0.0, 900.0))).await;
                let _ = cx.update_window(any, |_, window, cx| window.draw(cx).clear(cx));
            }
            // "then-as=<agent>", "then-say=<text>" and "then-wait=<seconds>" in COOP_GUI_TASKS: after
            // that wait the agent changes, the open task's conversation gets the message, and its
            // answer has that long before the shot. For a first agent that could not start.
            let after = |name: &str| std::env::var("COOP_GUI_TASKS").ok().and_then(|v| v.split(',').find_map(|k| k.strip_prefix(name).map(String::from)));
            if let Some(text) = after("then-say=") {
                let _ = window.update(cx, |shell, _, cx| {
                    if let Some(spec) = after("then-as=") {
                        shell.run_as_for_check(&spec);
                    }
                    shell.thread_input.update(cx, |i, cx| i.set_text(&text, cx));
                    shell.send_thread(cx);
                });
                let secs = after("then-wait=").and_then(|s| s.parse::<f32>().ok()).unwrap_or(0.0);
                cx.background_executor().timer(Duration::from_secs_f32(secs.clamp(0.0, 900.0))).await;
                let _ = cx.update_window(any, |_, window, cx| window.draw(cx).clear(cx));
            }
            // "all-say=<text>", "all-wait=<seconds>", "all-handoff=<project> <message>" and
            // "all-wait2=<seconds>" in COOP_GUI_TASKS: a real message to the All Projects
            // conversation, then a handoff sent to the named project's own agent. Both
            // conversations are printed after, so a check reads what really happened.
            // "all-remember": this window keeps and restores drafts as the everyday window does.
            // "all-show": after that restore, the All Projects conversation's draft and every
            // queued message are printed. For a check that starts the app a second time.
            if std::env::var("COOP_GUI_TASKS").is_ok_and(|v| v.split(',').any(|k| k == "all-remember")) {
                let _ = window.update(cx, |shell, _, cx| shell.restore_last(cx));
            }
            if std::env::var("COOP_GUI_TASKS").is_ok_and(|v| v.split(',').any(|k| k == "all-show")) {
                let _ = window.update(cx, |shell, _, cx| {
                    shell.set_scope(None, None, cx);
                    shell.show_agent(views::all_projects::KEY, cx);
                    eprintln!("RESTORED draft of {}: {:?}", views::all_projects::KEY, shell.agent_input.read(cx).text());
                    for (to, line) in shell.queues.lines() {
                        let who = match to {
                            queue::To::Agent(project) => format!("agent {project}"),
                            queue::To::Task(project, task) => format!("task {project}/{task}"),
                            queue::To::Fork(project, fork) => format!("fork {project}/{fork}"),
                        };
                        eprintln!("RESTORED queue of {who}: {:?}", line.items.iter().map(|m| m.text.as_str()).collect::<Vec<_>>());
                    }
                });
            }
            if let Some(text) = after("all-say=") {
                let seconds = |given: Option<String>| given.and_then(|s| s.parse::<f32>().ok()).unwrap_or(0.0).clamp(0.0, 900.0);
                let _ = window.update(cx, |shell, _, cx| {
                    shell.set_scope(None, None, cx);
                    shell.show_agent(views::all_projects::KEY, cx);
                    shell.agent_input.update(cx, |i, cx| i.set_text(&text, cx));
                    shell.send_agent(cx);
                    // "all-queue=<text>": a second message while the first is answered, so it waits.
                    // "all-draft=<text>": words left unsent in the box.
                    if let Some(queued) = after("all-queue=") {
                        shell.agent_input.update(cx, |i, cx| i.set_text(&queued, cx));
                        shell.send_agent(cx);
                    }
                    if let Some(draft) = after("all-draft=") {
                        shell.agent_input.update(cx, |i, cx| i.set_text(&draft, cx));
                    }
                });
                cx.background_executor().timer(Duration::from_secs_f32(seconds(after("all-wait=")))).await;
                let handed = after("all-handoff=");
                if let Some(about) = &handed {
                    let _ = window.update(cx, |shell, _, cx| {
                        shell.preview_handoff((0, 0, 0), about, cx);
                        eprintln!("HANDOFF preview: {:?}", shell.handoff.as_ref().map(|h| (&h.project, &h.dir, &h.message)));
                        shell.send_handoff(cx);
                        eprintln!("HANDOFF after send: {:?}", shell.handoff.as_ref().map(|h| &h.error));
                    });
                    cx.background_executor().timer(Duration::from_secs_f32(seconds(after("all-wait2=")))).await;
                }
                let _ = window.update(cx, |shell, _, _| {
                    let mut names = vec![views::all_projects::KEY.to_string()];
                    names.extend(handed.as_deref().and_then(|about| about.split_whitespace().next()).map(String::from));
                    for name in names {
                        match shell.project_threads.get(&name) {
                            Some(thread) => {
                                eprintln!("THREAD {name}:");
                                for item in thread.items().iter() {
                                    let (who, text) = match item {
                                        acp::Item::You(t) => ("you", t),
                                        acp::Item::Agent(t) => ("agent", t),
                                        acp::Item::Tool(t) => ("tool", t),
                                        acp::Item::Note(t) => ("note", t),
                                        acp::Item::Coop(t) => ("coop", t),
                                    };
                                    eprintln!("  [{who}] {text}");
                                }
                            }
                            None => eprintln!("THREAD {name}: none"),
                        }
                    }
                });
                let _ = cx.update_window(any, |_, window, cx| window.draw(cx).clear(cx));
            }
            // "grow" in COOP_GUI_TASKS: the open task's text gets longer after it was drawn, as when
            // an agent edits the task while its conversation is being read.
            if std::env::var("COOP_GUI_TASKS").is_ok_and(|v| v.split(',').any(|k| k == "grow")) {
                let _ = window.update(cx, |shell, _, cx| {
                    if let Some(docs) = shell.docs.as_mut() {
                        docs.task.push_str("\n\nA line the agent added.\n\nAnother one.\n\nAnd a third, so the page above the conversation is taller.\n");
                    }
                    cx.notify();
                });
                for _ in 0..3 {
                    let _ = cx.update_window(any, |_, window, cx| window.draw(cx).clear(cx));
                    cx.background_executor().timer(Duration::from_millis(120)).await;
                }
            }
            if hover_block
                && let Some(at) = window.update(cx, |shell, _, _| blocked_mark(shell)).ok().flatten() {
                    let _ = cx.update_window(any, |_, window, cx| {
                        window.dispatch_event(gpui::PlatformInput::MouseMove(gpui::MouseMoveEvent { position: at, pressed_button: None, modifiers: Default::default() }), cx);
                    });
                }
            // A key can open the viewer after the last draw: its pictures start loading in the next
            // one. Draw until they are loaded, or name the ones that did not load in time.
            let begun = std::time::Instant::now();
            let late = loop {
                let _ = cx.update_window(any, |_, window, cx| window.draw(cx).clear(cx));
                let late = window.update(cx, |shell, _, cx| loading_pictures(shell, cx)).unwrap_or_default();
                if late.is_empty() || begun.elapsed() > Duration::from_secs(10) {
                    break late;
                }
                cx.background_executor().timer(Duration::from_millis(50)).await;
            };
            if !late.is_empty() {
                eprintln!("coop-gui: no shot: {} did not load in 10 s", late.join(", "));
                cx.update(|cx| cx.quit());
                return;
            }
            // COOP_GUI_PERF=<frames>: the page is drawn again that many times and the cost of one
            // frame is printed: all of it, and the part that builds the page's elements.
            if let Some(frames) = std::env::var("COOP_GUI_PERF").ok().and_then(|n| n.parse::<u32>().ok()).filter(|n| *n > 0) {
                use std::sync::atomic::Ordering::Relaxed;
                let mut times = Vec::new();
                let built = (ui::RENDERED.0.load(Relaxed), ui::RENDERED.1.load(Relaxed));
                for _ in 0..frames {
                    let at = std::time::Instant::now();
                    // What the frame loop does before a frame counts too: an open console copies
                    // its new output into the text it draws.
                    let _ = window.update(cx, |shell, _, cx| {
                        shell.perf_tick(cx);
                        cx.notify()
                    });
                    let _ = cx.update_window(any, |_, window, cx| window.draw(cx).clear(cx));
                    times.push(at.elapsed().as_secs_f64() * 1000.);
                }
                times.sort_by(|a, b| a.total_cmp(b));
                let renders = (ui::RENDERED.1.load(Relaxed) - built.1).max(1);
                let build = (ui::RENDERED.0.load(Relaxed) - built.0) as f64 / 1e6 / renders as f64;
                println!("perf: frame {:.2} ms median, {:.2} ms worst of {frames}; building the page {build:.2} ms", times[times.len() / 2], times[times.len() - 1]);
            }
            let result = cx.update_window(any, |_, window, cx| {
                window.draw(cx).clear(cx);
                capture(window)
            });
            match result {
                Ok(Ok(image)) => match image.save(&path) {
                    Ok(()) => println!("{path} {}x{}", image.width(), image.height()),
                    Err(err) => eprintln!("coop-gui: could not write {path}: {err}"),
                },
                Ok(Err(err)) => eprintln!("coop-gui: could not render the frame: {err:#}"),
                Err(err) => eprintln!("coop-gui: the window closed before the shot: {err:#}"),
            }
            cx.update(|cx| cx.quit());
        })
        .detach();
    });
}

/// Whether this run counts its frames (`COOP_GUI_FPS`). The sample data then moves only when it
/// changes, as real data does, so the count is the one a real project gives.
pub(crate) fn counting_frames() -> bool {
    fps_report().is_some()
}

/// For a picture (`COOP_GUI_STEPS=open`): every run of steps and every step's detail is drawn
/// unfolded, to show what a real agent's steps carry without a click.
/// Set for a window made for a picture or a check: nobody sees it, and it must not start
/// work beside the app a person has open.
pub(crate) static HIDDEN_WINDOW: std::sync::atomic::AtomicBool = std::sync::atomic::AtomicBool::new(false);

pub(crate) fn steps_unfolded() -> bool {
    static OPEN: std::sync::OnceLock<bool> = std::sync::OnceLock::new();
    *OPEN.get_or_init(|| cfg!(feature = "shots") && std::env::var("COOP_GUI_STEPS").is_ok_and(|v| v == "open"))
}

fn fps_report() -> Option<u32> {
    std::env::var("COOP_GUI_FPS").ok().and_then(|s| s.parse().ok()).filter(|s| *s > 0)
}

/// Pictures the frame still needs. Asking for a picture starts its load.
fn loading_pictures(shell: &Shell, cx: &mut gpui::App) -> Vec<String> {
    let Some(view) = shell.lightbox.as_ref() else {
        // Screens makes thumbnails one at a time. Wait for GPUI to decode each tile too,
        // including the original picture when Quick Look could not make a thumbnail.
        if shell.mode == Mode::Demo && shell.page == Page::Tasks && shell.task_group == model::TaskGroup::Screens {
            return shell
                .thumbs
                .iter()
                .filter_map(|(path, (_, thumb))| {
                    let waiting = match thumb {
                        ui::Thumb::Waiting => true,
                        ui::Thumb::Made(file) => {
                            cx.fetch_asset::<gpui::ImgResourceLoader>(&gpui::Resource::Path(file.as_path().into())).is_none()
                        }
                        ui::Thumb::Failed => picture::picture(std::path::Path::new(path)).is_ok_and(|p| p.decoded(cx).is_none()),
                    };
                    waiting.then(|| path.clone())
                })
                .collect();
        }
        // No viewer: the pictures among the uncommitted changes, when that page is open.
        let late = if shell.page == Page::Review { shell.checkout_pictures_late(cx) } else { 0 };
        // Blocked activity reads its history when it opens: the frame waits for the list.
        if shell.page == Page::Network && shell.activity.open && shell.activity.loading {
            return vec!["blocked history".to_string()];
        }
        return vec!["changed picture".to_string(); late];
    };
    let marks = view.diff.as_ref().filter(|_| view.marks && view.pair().is_some());
    let mut late: Vec<String> = [Some(view.at), view.other].into_iter().flatten().filter_map(|i| view.shots.get(i).cloned()).collect();
    match marks.map(|d| d.result.as_ref()) {
        Some(None) => return vec!["comparison".to_string()],
        Some(Some(Ok(m))) => late.push(m.mask.to_string_lossy().into_owned()),
        _ => {}
    }
    // The picture of the differences is the app's own file, drawn from its path.
    let mask = match marks.map(|d| d.result.as_ref()) {
        Some(Some(Ok(m))) => Some(m.mask.to_string_lossy().into_owned()),
        _ => None,
    };
    // A picture the viewer does not decode never loads: its place says why, and the shot shows that.
    late.retain(|p| {
        let path = std::path::Path::new(p);
        if view.own || Some(p.as_str()) == mask.as_deref() {
            return cx.fetch_asset::<gpui::ImgResourceLoader>(&gpui::Resource::Path(path.into())).is_none();
        }
        picture::picture(path).is_ok_and(|picture| picture.decoded(cx).is_none())
    });
    late
}

#[cfg(feature = "shots")]
fn capture(window: &mut gpui::Window) -> anyhow::Result<image::RgbaImage> {
    window.render_to_image()
}

#[cfg(not(feature = "shots"))]
fn capture(_window: &mut gpui::Window) -> anyhow::Result<image::RgbaImage> {
    anyhow::bail!("this build has no off-screen renderer; build with the shots feature")
}

/// Where a blocked attempt's mark sits on the throughput chart right now, for
/// the checks that point at one. The chart keeps moving, so this is good for
/// the next frame only.
fn blocked_mark(shell: &Shell) -> Option<gpui::Point<gpui::Pixels>> {
    let place = shell.chart_box.get();
    let world = shell.shared().world.lock().ok()?;
    let traffic = world.throughput(&shell.scope);
    let window_s = if shell.page == Page::Network { 120.0 } else { 90.0 };
    let end = charts::time_edge(traffic.newest(), traffic.lag);
    let start = end - window_s;
    let event = world
        .net
        .blocks
        .iter()
        .find(|e| e.t > start + window_s * 0.25 && e.t < end - window_s * 0.25 && shell.scope.has_run(&e.project, &e.run))?;
    let x = f32::from(place.origin.x) + ((event.t - start) / window_s) as f32 * f32::from(place.size.width);
    Some(point(px(x), place.origin.y + place.size.height / 2.0))
}

/// For a picture: puts real ids of the simulated project in a reply's text. `{todo1}` and
/// `{todo2}` become two of its todo tasks, `{done1}` one that is done.
/// For a shot hook: the first task whose title holds `title`, by project and id, with its pictures.
fn task_titled(shell: &Shell, title: &str) -> Option<(String, String, Vec<model::Shot>)> {
    let shared = shell.shared().clone();
    let world = shared.world.lock().unwrap_or_else(|e| e.into_inner());
    let mut tasks = world.projects.iter().flat_map(|p| p.tasks.iter().map(move |t| (p, t)));
    tasks.find(|(_, t)| t.title.contains(title)).map(|(p, t)| (p.name.clone(), t.id.clone(), t.more.shots.clone()))
}

fn demo_ids(shell: &ui::Shell, project: &str, text: String) -> String {
    let world = shell.shared().world.lock().unwrap_or_else(|e| e.into_inner());
    let Some(p) = world.project(project) else { return text };
    let ids = |state: model::TaskState| p.tasks.iter().filter(|t| t.state == state && t.worker.is_none() && t.fork.is_none()).map(|t| t.id.clone()).collect::<Vec<_>>();
    let (todo, done) = (ids(model::TaskState::Todo), ids(model::TaskState::Done));
    let at = |list: &[String], i: usize| list.get(i).cloned().unwrap_or_default();
    text.replace("{todo1}", &at(&todo, 0)).replace("{todo2}", &at(&todo, 1)).replace("{done1}", &at(&done, 0))
}
