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
mod history;
mod housekeeping;
mod input;
mod live;
mod markdown;
mod model;
mod onboard;
mod queue;
mod setup;
mod shelltool;
mod shot_diff;
mod start;
mod updater;
mod theme;
mod ui;
mod views;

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
        StepRight,
        StepUp,
        LineUp,
        LineDown,
        LineComment,
        StepDown,
        NextUnviewed,
        QuickSwitch,
        CopyDebugInfo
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
                shell.go(page, cx)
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

fn menus_and_keys(cx: &mut App, checks_available: bool) {
    cx.on_action(|_: &FocusNext, cx| with_window(cx, |shell, window, cx| shell.tab(true, window, cx)));
    cx.on_action(|_: &FocusPrevious, cx| with_window(cx, |shell, window, cx| shell.tab(false, window, cx)));
    cx.on_action(|_: &ToggleList, cx| with_shell(cx, |shell, cx| shell.toggle_list(cx)));
    cx.on_action(|_: &Quit, cx| cx.quit());
    cx.on_action(|_: &CloseWindow, cx| cx.quit());
    cx.on_action(|_: &OpenProject, cx| with_shell(cx, |shell, cx| shell.choose_project(cx)));
    // A probe, screenshot or self-test must never start a real update session.
    if checks_available && let Some(updates) = updater::Updater::start() {
        cx.set_global(updates);
    }
    cx.on_action(|_: &AboutCoop, cx| with_window(cx, |shell, window, cx| shell.open_sheet(ui::Sheet::About, window, cx)));
    cx.on_action(|_: &Settings, cx| with_window(cx, |shell, window, cx| shell.open_sheet(ui::Sheet::Settings, window, cx)));
    cx.on_action(|_: &CheckForUpdates, cx| with_window(cx, Shell::check_updates));
    cx.on_action(|_: &Diagnostics, cx| with_shell(cx, |shell, cx| {
        shell.sheet = None;
        if shell.lightbox.is_some() { shell.close_lightbox(cx); }
        if !shell.is_bare() {
            shell.go(Page::Boxes, cx);
        }
        shell.show_diagnostics(cx);
    }));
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
            if !window.context_stack().iter().any(|context| context.contains("TextInput")) {
                views::review::advance(shell, cx);
            }
        })
    });
    cx.on_action(|_: &GoBack, cx| with_shell(cx, |shell, cx| shell.go_back(cx)));
    cx.on_action(|_: &GoForward, cx| with_shell(cx, |shell, cx| shell.go_forward(cx)));
    // The screenshot viewer's keys. They do nothing while it is closed.
    cx.on_action(|_: &Dismiss, cx| with_shell(cx, |shell, cx| shell.dismiss(cx)));
    cx.on_action(|_: &ZoomIn, cx| with_shell(cx, |shell, cx| shell.lightbox_zoom(1.4, cx)));
    cx.on_action(|_: &ZoomOut, cx| with_shell(cx, |shell, cx| shell.lightbox_zoom(1.0 / 1.4, cx)));
    cx.on_action(|_: &ZoomFit, cx| with_shell(cx, |shell, cx| shell.lightbox_fit(cx)));
    cx.on_action(|_: &StepLeft, cx| {
        with_shell(cx, |shell, cx| {
            if shell.lightbox.is_some() {
                shell.lightbox_step(false, -1, cx)
            }
        })
    });
    cx.on_action(|_: &StepRight, cx| {
        with_shell(cx, |shell, cx| {
            if shell.lightbox.is_some() {
                shell.lightbox_step(false, 1, cx)
            }
        })
    });
    cx.on_action(|_: &StepUp, cx| with_window(cx, |shell, window, cx| shell.arrow(-1, window, cx)));
    cx.on_action(|_: &StepDown, cx| with_window(cx, |shell, window, cx| shell.arrow(1, window, cx)));
    cx.on_action(|_: &QuickSwitch, cx| with_window(cx, |shell, window, cx| shell.toggle_switcher(window, cx)));
    go_on::<GoOverview>(cx, Page::Overview);
    go_on::<GoNeeds>(cx, Page::Needs);
    go_on::<GoTasks>(cx, Page::Tasks);
    go_on::<GoReview>(cx, Page::Review);
    go_on::<GoNetwork>(cx, Page::Network);
    go_on::<GoBoxes>(cx, Page::Boxes);
    go_on::<GoAccounts>(cx, Page::Accounts);
    cx.bind_keys([
        KeyBinding::new("tab", FocusNext, None),
        KeyBinding::new("shift-tab", FocusPrevious, None),
        KeyBinding::new("cmd-,", Settings, None),
        KeyBinding::new("cmd-q", Quit, None),
        KeyBinding::new("cmd-j", AskAgent, None),
        KeyBinding::new("cmd-k", QuickSwitch, None),
        KeyBinding::new("cmd-shift-u", NextUnviewed, None),
        KeyBinding::new("cmd-w", CloseWindow, None),
        KeyBinding::new("cmd-o", OpenProject, None),
        KeyBinding::new("cmd-1", GoOverview, None),
        KeyBinding::new("cmd-2", GoNeeds, None),
        KeyBinding::new("cmd-3", GoTasks, None),
        KeyBinding::new("cmd-4", GoReview, None),
        KeyBinding::new("cmd-5", GoNetwork, None),
        KeyBinding::new("cmd-6", GoBoxes, None),
        KeyBinding::new("cmd-7", GoAccounts, None),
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
        // After the window's own arrows: of two bindings that match, the later one wins.
        KeyBinding::new("up", LineUp, Some("Diff")),
        KeyBinding::new("down", LineDown, Some("Diff")),
        KeyBinding::new("enter", LineComment, Some("Diff")),
    ]);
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
            MenuItem::action("Close Window", CloseWindow),
            MenuItem::separator(),
            MenuItem::action("Quit co:op", Quit),
        ]),
        Menu::new("File").items([MenuItem::action("Open Project…", OpenProject)]),
        Menu::new("View").items([
            MenuItem::action("Overview", GoOverview),
            MenuItem::action("Needs You", GoNeeds),
            MenuItem::action("Tasks", GoTasks),
            MenuItem::action("Review", GoReview),
            MenuItem::action("Network", GoNetwork),
            MenuItem::action("Boxes", GoBoxes),
            MenuItem::action("Accounts", GoAccounts),
            MenuItem::separator(),
            MenuItem::action("Super Agent", AskAgent),
            MenuItem::action("Go to…", QuickSwitch),
            MenuItem::separator(),
            MenuItem::action("Back", GoBack),
            MenuItem::action("Forward", GoForward),
        ]),
        Menu::new("Help").items([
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

  With no paths, shows the projects coop has run in lately.

OPTIONS
  --demo            start on simulated data
  --page <name>     overview, needs-you, tasks, review, network, boxes or accounts
  --size <WxH>      window size, for example 1440x900
  --shot <file>     render one frame to a PNG and quit
  --shot-after <s>  seconds to wait before --shot (default 3)
  --open-task       with --shot: open the first blocked task's detail
  --scope <p[:a]>   start narrowed to a project, or to one agent in it named
                    as the rail names it, for example atlas-api:loop
  --selftest        click through a hidden window on simulated data and
                    report what worked; exits 1 on a failure
  --check-bundle    say which coop, history reader and updater this app carries,
                    and exit 1 when one it should carry is missing
  --notify-test     post one test notification and quit
  --answer-test <a> with one project path: answer its first blocked task with
                    <a> through the window, for real, and report what coop said
  --land <what>     open the Review page on fork:<project>/<name>,
                    branch:<project> or commit:<project> (its newest commit
                    that closed a task); --tab summary, files, checks or
                    activity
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
  cmd-1 to cmd-7    Overview, Needs you, Tasks, Review, Network, Boxes, Accounts
  cmd-[ and cmd-]   back and forward
  cmd-j             ask the project agent
  cmd-,             settings
  cmd-k             go to a project, fork, task or command tab by typing
  cmd-shift-u       next file in a checkout, next unviewed file or comment in a review
  Tab, Shift-Tab    move keyboard focus
  cmd-w, cmd-q      close the window and quit
";

struct Args {
    mode: Mode,
    page: Page,
    size: (f32, f32),
    shot: Option<String>,
    shot_after: f32,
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

fn args() -> Args {
    let mut a = Args {
        mode: Mode::Live,
        page: Page::Overview,
        size: (1440.0, 900.0),
        shot: None,
        shot_after: 3.0,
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
                Some(tab) => a.tab = Some(tab),
                None => fail("--tab takes summary, files, checks or activity"),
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
                // The views of the scratch repositories it reads go in its own folder, removed at its end.
                git::set_root(std::env::temp_dir().join(format!("coop-gui-brief-{}", std::process::id())).join("gitviews"));
                a.selftest = true;
                a.mode = Mode::Demo;
                a.size = (1440.0, 900.0);
            }
            "--page" => match it.next().as_deref().and_then(Page::parse) {
                Some(p) => a.page = p,
                None => fail("--page takes overview, needs-you, tasks, review, network, boxes or accounts"),
            },
            "--size" => match it.next().and_then(|s| s.split_once('x').and_then(|(w, h)| Some((w.parse().ok()?, h.parse().ok()?)))) {
                Some(s) => a.size = s,
                None => fail("--size takes WxH, for example 1440x900"),
            },
            "--shot" => match it.next() {
                Some(p) => a.shot = Some(p),
                None => fail("--shot takes a file path"),
            },
            "--shot-after" => match it.next().and_then(|s| s.parse().ok()) {
                Some(s) => a.shot_after = s,
                None => fail("--shot-after takes seconds"),
            },
            flag if flag.starts_with('-') => fail(&format!("unknown option {flag}")),
            path => a.projects.push(path.to_string()),
        }
    }
    let probes = [a.answer_test.is_some(), a.comment_test.is_some(), a.land_test.is_some(), a.checks_test.is_some(), a.push_test]
        .into_iter()
        .filter(|enabled| *enabled)
        .count();
    if probes > 0 && (probes != 1 || a.projects.len() != 1 || a.mode == Mode::Demo || a.notify_test || a.shot.is_some()) {
        fail("Run one live test with exactly one disposable project folder");
    }
    if a.mode == Mode::Live {
        a.projects = live::project_paths(&a.projects).unwrap_or_else(|e| fail(&e));
    }
    a
}

fn fail(msg: &str) -> ! {
    eprintln!("coop-gui: {msg}\n\n{HELP}");
    std::process::exit(2);
}

fn main() {
    // `--approve-probe <dir> <y|n|wait-y|wait-n>` checks the approval session against a real coop, with no window.
    let probe: Vec<String> = std::env::args().collect();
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
        Mode::Demo => demo::spawn_once(demo.clone()),
        Mode::Live => {
            live::spawn(live.clone(), args.projects.clone());
            housekeeping::daily();
        }
    }

    application().with_assets(theme::Assets).run(move |cx: &mut App| {
        if let Err(err) = cx.text_system().add_fonts(theme::fonts()) {
            eprintln!("coop-gui: could not load the bundled fonts: {err:#}");
        }
        // A start with no arguments is a person opening the app: it shows what it showed last,
        // where it was on screen.
        let remember = std::env::args().len() == 1;
        let last: Vec<f32> = if remember { std::fs::read_to_string(live::state_file()).unwrap_or_default().lines().find_map(|l| l.strip_prefix("window=").map(|w| w.split(',').filter_map(|n| n.parse().ok()).collect())).unwrap_or_default() } else { Vec::new() };
        let bounds = match last[..] {
            [x, y, w, h] if w >= 1180.0 && h >= 720.0 => Bounds::new(point(px(x), px(y)), size(px(w), px(h))),
            _ => Bounds::centered(None, size(px(args.size.0), px(args.size.1)), cx),
        };
        let options = WindowOptions {
            window_bounds: Some(WindowBounds::Windowed(bounds)),
            titlebar: Some(TitlebarOptions { title: Some("co:op".into()), appears_transparent: true, traffic_light_position: Some(point(px(18.), px(18.))) }),
            window_min_size: Some(size(px(1180.), px(720.))),
            show: args.shot.is_none() && !args.selftest && args.answer_test.is_none() && args.land_test.is_none() && args.comment_test.is_none() && !args.push_test && args.checks_test.is_none() && args.setup_test.is_none(),
            focus: args.shot.is_none() && !args.selftest && args.answer_test.is_none() && args.land_test.is_none() && args.comment_test.is_none() && !args.push_test && args.checks_test.is_none() && args.setup_test.is_none(),
            ..Default::default()
        };
        let (mode, page, shot, shot_after, open_task, selftest, scope, notify_test, answer_test) = (args.mode, args.page, args.shot.clone(), args.shot_after, args.open_task, args.selftest, args.scope.clone(), args.notify_test, args.answer_test.clone());
        let (land, tab, land_test, open_box, hover_block) = (args.land.clone(), args.tab.clone(), args.land_test.clone(), args.open_box.clone(), args.hover_block);
        let checks_test = args.checks_test.clone();
        let setup_test = args.setup_test.clone();
        let (comments, compose, comment_test, push_test) = (args.comments.clone(), args.compose, args.comment_test.clone(), args.push_test);
        let checks_available = mode == Mode::Live && options.show && !notify_test;
        let window = cx.open_window(options, move |_, cx| cx.new(|cx| Shell::new(live, demo, mode, page, cx)));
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
                let ok = setup_for_real(window, dir, cx).await;
                cx.update(|cx| cx.quit());
                std::process::exit(if ok { 0 } else { 1 });
            }
            if let Some(fork) = checks_test {
                let ok = land_for_real(window, fork, model::OpKind::Checks, cx).await;
                cx.update(|cx| cx.quit());
                std::process::exit(if ok { 0 } else { 1 });
            }
            if let Some(fork) = land_test {
                let ok = land_for_real(window, fork, model::OpKind::Merge, cx).await;
                cx.update(|cx| cx.quit());
                std::process::exit(if ok { 0 } else { 1 });
            }
            if let Some(answer) = answer_test {
                // "@work-here" has the first todo task's agent do the task in the project folder.
                let ok = if answer == "@work-here" { work_for_real(window, cx).await } else { answer_for_real(window, answer, cx).await };
                cx.update(|cx| cx.quit());
                std::process::exit(if ok { 0 } else { 1 });
            }
            if let Some(text) = comment_test {
                let ok = comment_for_real(window, text, cx).await;
                cx.update(|cx| cx.quit());
                std::process::exit(if ok { 0 } else { 1 });
            }
            if push_test {
                let ok = push_for_real(window, cx).await;
                cx.update(|cx| cx.quit());
                std::process::exit(if ok { 0 } else { 1 });
            }
            if selftest {
                let ok = self_test(window, cx).await;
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
            // list to its end.
            if let Ok(what) = std::env::var("COOP_GUI_DO") {
                cx.background_executor().timer(Duration::from_millis(if mode == Mode::Demo { 600 } else { 6000 })).await;
                let _ = window.update(cx, |shell, _, cx| match what.split_once(':').unwrap_or((what.as_str(), "")) {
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
                    ("fork-edits", _) => shell.show_fork_edits(true, cx),
                    // Fetch and rebase, as Shipped's header presses it. It pulls for real in every
                    // project in view, so give it scratch projects.
                    ("pull", _) => shell.fetch_and_rebase(cx),
                    // The Review list scrolled to its end, where older commits are read next.
                    ("end", _) => {
                        shell.scroll("landing").handle.scroll_to_bottom();
                        cx.notify();
                    }
                    // Push all, on simulated data only: it would push for real.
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
                    // A setup the last window was closed on, as the next window opens it again.
                    ("resume", dir) => shell.resume_setup(dir.to_string(), cx),
                    // The sample project as the welcome page opens it, with its way back.
                    ("visit", _) => {
                        shell.visiting_demo = true;
                        cx.notify();
                    }
                    _ => {}
                });
            }
            if !comments.is_empty() || compose.is_some() {
                // The diff has to be read before a comment can name its line.
                cx.background_executor().timer(Duration::from_millis(if mode == Mode::Demo { 300 } else { 4000 })).await;
                let _ = window.update(cx, |shell, _, cx| {
                    for (row, text) in comments {
                        shell.composing = Some(row);
                        shell.comment_input.update(cx, |input, cx| input.set_text(&text, cx));
                        shell.add_comment(cx);
                    }
                    // COOP_GUI_FIRST_READ asks for a first read, so the picture shows its findings.
                    if std::env::var("COOP_GUI_FIRST_READ").is_ok() {
                        shell.first_read(cx);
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
                cx.update(|cx| cx.activate(true));
                return;
            };
            cx.background_executor().timer(Duration::from_secs_f32(shot_after)).await;
            if open_task {
                let _ = window.update(cx, |shell, _, cx| shell.open_first_blocked(cx));
                cx.background_executor().timer(Duration::from_millis(400)).await;
            }
            // COOP_GUI_SETUP shows one stage of a first launch: welcome, first, stopped, connect, review, look, prepare, ready or add.
            #[cfg(feature = "shots")]
            if let Ok(stage) = std::env::var("COOP_GUI_SETUP") {
                // "look" is the review stage reached by pressing Look at the files.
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
                            ("group", "label") => shell.task_group = model::TaskGroup::Label,
                            ("group", "timeline") => shell.task_group = model::TaskGroup::Timeline,
                            ("group", "screens") => shell.task_group = model::TaskGroup::Screens,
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
                            ("consoles", n) => {
                                for k in 1..=n.parse::<usize>().unwrap_or(0) {
                                    let argv = ["sh".to_string(), "-c".to_string(), format!("echo check {k}")];
                                    if let Some(c) = shell.start_console(&format!("Check {k} · atlas-api"), "/tmp", &argv, false, cx) {
                                        shell.show_console(c, cx);
                                    }
                                }
                            }
                            // The console after a command that printed a few lines. Live mode only.
                            ("console", _) => shell.console("Loop · Say hi", "/tmp", &["sh".to_string(), "-c".to_string(), std::env::var("COOP_GUI_CONSOLE_CMD").unwrap_or_else(|_| "echo first line; seq 1 30; echo a long line that should wrap when the window is narrow enough to need it: the quick brown fox jumps over the lazy dog again and again and again and again and again and again and again and again and again and again".to_string())], false, cx),
                            ("discard", _) => shell.confirm_discard = true,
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
                            // The drawer with a project's conversation.
                            ("agent", how) => {
                                shell.show_agent("atlas-api", cx);
                                if let Some(t) = shell.project_threads.get("atlas-api") {
                                    t.push(acp::Item::You("What is stuck?".into()));
                                    t.push(acp::Item::Tool("tasks_list".into()));
                                    t.push(acp::Item::Agent("Two tasks wait for your answer, and the csv-export fork failed its checks.".into()));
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
                                    // "agent=reopen-made": that task filed.
                                    if how.starts_with("reopen") {
                                        let done = {
                                            let world = shell.shared().world.lock().unwrap_or_else(|e| e.into_inner());
                                            let p = world.project("atlas-api");
                                            let done = p.and_then(|p| p.tasks.iter().find(|t| t.state == model::TaskState::Done));
                                            done.map(|t| (t.id.clone(), t.title.clone(), t.path.clone()))
                                        };
                                        if let Some((id, title, path)) = done {
                                            let feedback =
                                                "Add a native Fix missing tools button that installs what the check found missing.";
                                            t.push(acp::Item::You("The tools check should fix what it finds".into()));
                                            t.push(acp::Item::Agent(format!(
                                                "I can send that back to the task that added the check.\n\n\
                                                 ```actions\nreopen {id} {feedback}\n```"
                                            )));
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
                                            shell.followups.insert((t.key(), t.items().len() - 1, 1000), followup);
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
                                if how == "long" {
                                    shell.attach_files(vec!["/tmp/before.png".into()], 1, cx);
                                    shell.agent_input.update(cx, |f, cx| f.insert("what about this one?", cx));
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
                                    let state = match stage { "starting" | "stalled" => State::Starting, "failed" => State::Failed("No provider is signed in".into()), "waiting" => State::Waiting, _ => State::Working };
                                    let mut thread = acp::Thread::shown(said, state);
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
                            // "queue=|<text>|<text>": each sent in the open task while its agent works, an
                            // empty one as typed; "queue-stop" presses Stop; "queue-edit=<n>" opens one.
                            ("queue", list) => {
                                for text in list.split('|') {
                                    if !text.is_empty() {
                                        shell.thread_input.update(cx, |i, cx| i.set_text(text, cx));
                                    }
                                    shell.send_thread(cx);
                                }
                            }
                            ("queue-stop", _) => shell.stop_thread(cx),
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
                            ("problem", text) => shell.shared().update(|w| w.notes.push(live::plain_problem("soak", text))),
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
                            ("merge-dirty", at) => {
                                let (at, exit) = at.split_once(':').unwrap_or((at, "3"));
                                let (project, fork) = at.split_once('/').unwrap_or((at, ""));
                                let op = {
                                    let world = shell.shared().world.lock().unwrap_or_else(|e| e.into_inner());
                                    demo::refused_merge(&world, project, fork, exit.parse().unwrap_or(3))
                                };
                                shell.check_runs.insert((true, project.to_string(), fork.to_string()), std::sync::Arc::new(op));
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
                            // "service-rules=<project>": its services have no network rules, so new runs wait.
                            ("service-rules", project) => shell.demo.update(|w| demo::services_need_rules(w, project)),
                            ("approval", project) => shell.open_approval(project, cx),
                            ("blocked", at) => {
                                let (project, host) = at.split_once(':').unwrap_or((at, ""));
                                shell.open_blocked(project, host, None, cx)
                            }
                            // The panel as it is before coop approve has printed anything.
                            ("approval-wait", project) => {
                                shell.open_approval(project, cx);
                                shell.approve = Some(approve::Session::simulated(project, None));
                            }
                            // coop's offer to add the rules a project's services lack.
                            ("approval-rules", project) => {
                                shell.demo.update(|w| demo::services_need_rules(w, project));
                                shell.open_approval(project, cx);
                            }
                            // MCP servers and dependencies that changed since the last approval,
                            // waiting on the Network page, and open in the panel.
                            ("unapproved", project) => shell.demo.update(|w| demo::unapproved(w, project)),
                            ("approval-mcp", project) => {
                                shell.demo.update(|w| demo::unapproved(w, project));
                                shell.open_approval(project, cx);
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
                            // stopped, its console open on coop up's questions; "services-files" after a
                            // yes to the volumes, "services-started" after both.
                            (hook @ ("services" | "services-files" | "services-started"), project) => {
                                shell.demo.update(|w| demo::services(w, project, false));
                                shell.set_scope(Some(project.to_string()), None, cx);
                                shell.services(project, "", ui::ServiceAction::Start, cx);
                                if hook != "services" {
                                    shell.answer_demo_services(true, cx);
                                }
                                if hook == "services-started" {
                                    shell.answer_demo_services(true, cx);
                                }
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
                            // A review coop answers only at a terminal.
                            ("approval-terminal", project) => {
                                shell.open_approval(project, cx);
                                let mut doc = shell.approve.as_ref().and_then(|s| s.doc()).unwrap_or_else(|| serde_json::json!({"pending": true}));
                                doc["needs_terminal"] = "SSH host git.example.com:22 has no saved host key.\nIts key is read and confirmed at a terminal.".into();
                                shell.approve = Some(approve::Session::simulated(project, Some(doc)));
                            }
                            ("new", _) => shell.start_task(window, cx),
                            ("open", title) => shell.open_task_titled(title, cx),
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
                            ("activity", how) => shell.open_activity(how == "hosts", false, cx),
                            ("lightbox", n) => {
                                let shots = shell.docs.as_ref().map(|d| d.shots.clone()).unwrap_or_default();
                                shell.open_lightbox(shots, n.parse().unwrap_or(0), cx);
                            }
                            // The viewer on the files named, then "compare" and "zoom=<times>" for a shot.
                            // A box drawn on the open picture, waiting for its comment.
                            ("note", _) => {
                                if let Some(view) = shell.lightbox.as_mut() {
                                    view.about.get_or_insert((false, "atlas-api".into(), "x".into()));
                                    view.noting = true;
                                    view.mark = Some((300.0, 200.0, 900.0, 520.0));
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
                    let _ = cx.update_window(any, |_, window, cx| {
                        let delta = gpui::ScrollDelta::Pixels(gpui::point(gpui::px(0.), gpui::px(dy)));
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

#[cfg(feature = "shots")]
fn capture(window: &mut gpui::Window) -> anyhow::Result<image::RgbaImage> {
    window.render_to_image()
}

#[cfg(not(feature = "shots"))]
fn capture(_window: &mut gpui::Window) -> anyhow::Result<image::RgbaImage> {
    anyhow::bail!("this build has no off-screen renderer; build with the shots feature")
}

/// Draws the window until `ready` holds, for at most ten seconds, so a check acts on what the
/// window shows rather than on what a fixed wait hoped it would show. False, naming `what`, when
/// it never did.
async fn draw_until(
    window: gpui::AnyWindowHandle,
    cx: &mut gpui::AsyncApp,
    what: &str,
    mut ready: impl FnMut(&mut gpui::AsyncApp) -> bool,
) -> bool {
    let until = std::time::Instant::now() + Duration::from_secs(10);
    loop {
        let _ = cx.update_window(window, |_, window, cx| window.draw(cx).clear(cx));
        if ready(cx) {
            return true;
        }
        if std::time::Instant::now() > until {
            println!("     not ready after 10 s: {what}");
            return false;
        }
        cx.background_executor().timer(Duration::from_millis(50)).await;
    }
}

/// Points at something that moves while the window runs (a chart that scrolls with the clock, a
/// row the simulation moves): from blank space, then in each frame to where `find` says it is now,
/// until `shown` holds, for at most ten seconds. Each move is drawn at once, so the place is never
/// more than one frame old. The last place pointed at, if any.
async fn point_until(
    window: WindowHandle<Shell>,
    cx: &mut gpui::AsyncApp,
    what: &str,
    find: impl Fn(&Shell) -> Option<gpui::Point<gpui::Pixels>>,
    shown: impl Fn(&Shell) -> bool,
) -> Option<gpui::Point<gpui::Pixels>> {
    let any: gpui::AnyWindowHandle = window.into();
    let point_to = |cx: &mut gpui::AsyncApp, position| {
        let moved = gpui::MouseMoveEvent { position, pressed_button: None, modifiers: Default::default() };
        let _ = cx.update_window(any, |_, window, cx| {
            window.dispatch_event(gpui::PlatformInput::MouseMove(moved), cx);
            window.draw(cx).clear(cx);
        });
    };
    // Blank header space, where no tooltip opens: the target sees the pointer enter.
    point_to(cx, point(px(700.), px(40.)));
    let mut at = None;
    draw_until(any, cx, what, |cx| {
        let now = window.update(cx, |shell, _, _| find(shell)).ok().flatten();
        // A move that is not needed is left out: the place drifts by a fraction of a pixel as the
        // clock runs, and the pointer stays put while the tooltip's delay runs.
        let moved = |p: &gpui::Point<gpui::Pixels>| {
            at.is_none_or(|a: gpui::Point<gpui::Pixels>| (p.x - a.x).abs() > px(2.) || (p.y - a.y).abs() > px(2.))
        };
        if let Some(position) = now.filter(moved) {
            point_to(cx, position);
            at = Some(position);
        }
        window.update(cx, |shell, _, _| shown(shell)).unwrap_or(false)
    })
    .await;
    at
}

/// Sends real mouse and key events into the hidden window and checks what the
/// view did with them. Positions assume the 1440x900 layout on simulated data.
async fn self_test(window: WindowHandle<Shell>, cx: &mut gpui::AsyncApp) -> bool {
    use gpui::{KeyDownEvent, Keystroke, Modifiers, MouseButton, MouseDownEvent, MouseMoveEvent, MouseUpEvent, PlatformInput};

    let any: gpui::AnyWindowHandle = window.into();
    cx.background_executor().timer(Duration::from_millis(1500)).await;
    let send = |cx: &mut gpui::AsyncApp, events: Vec<PlatformInput>| {
        let _ = cx.update_window(any, |_, window, cx| {
            window.draw(cx).clear(cx);
            for event in events {
                window.dispatch_event(event, cx);
            }
            window.draw(cx).clear(cx);
        });
    };
    let click = |cx: &mut gpui::AsyncApp, x: f32, y: f32| {
        let position = point(px(x), px(y));
        let modifiers = Modifiers::default();
        send(
            cx,
            vec![
                PlatformInput::MouseMove(MouseMoveEvent { position, pressed_button: None, modifiers }),
                PlatformInput::MouseDown(MouseDownEvent {
                    button: MouseButton::Left,
                    position,
                    modifiers,
                    click_count: 1,
                    first_mouse: false,
                }),
                PlatformInput::MouseUp(MouseUpEvent { button: MouseButton::Left, position, modifiers, click_count: 1 }),
            ],
        );
    };
    let key = |cx: &mut gpui::AsyncApp, stroke: &'static str| {
        if let Ok(keystroke) = Keystroke::parse(stroke) {
            send(
                cx,
                vec![
                    PlatformInput::KeyDown(KeyDownEvent { keystroke: keystroke.clone(), is_held: false, prefer_character_input: false }),
                    PlatformInput::KeyUp(gpui::KeyUpEvent { keystroke }),
                ],
            );
        }
    };
    let state =
        |cx: &mut gpui::AsyncApp| {
            window
                .update(cx, |shell, _, _| (shell.page, shell.task.is_some(), shell.mode == Mode::Demo, shell.toast.is_some()))
                .unwrap_or((Page::Overview, false, true, false))
        };
    let scope = |cx: &mut gpui::AsyncApp| window.update(cx, |shell, _, _| shell.scope.clone()).unwrap_or_default();

    // With COOP_GUI_SNAPS set to a folder, the test saves what the window
    // showed at each named point, to see why a click missed.
    let snap = |cx: &mut gpui::AsyncApp, name: &str| {
        if let Ok(dir) = std::env::var("COOP_GUI_SNAPS")
            && let Ok(Ok(image)) = cx.update_window(any, |_, window, cx| {
                window.draw(cx).clear(cx);
                capture(window)
            })
        {
            let _ = image.save(format!("{dir}/{name}.png"));
        }
    };
    let mut failed = 0;
    let mut check = |name: &str, ok: bool| {
        println!("{}  {name}", if ok { "ok  " } else { "FAIL" });
        if !ok {
            failed += 1;
        }
    };

    let ticks = window.update(cx, |shell, _, _| shell.ticks).unwrap_or(0);
    check("the repaint timer runs", ticks >= 5);
    key(cx, "cmd-,");
    check("Command-comma opens Settings", window.update(cx, |s, _, _| s.sheet == Some(ui::Sheet::Settings)).unwrap_or(false));
    // Simulate a scheduled offer in the hidden window. No actual updater runs here.
    let _ = window.update(cx, |s, _, cx| {
        let last_check = std::time::SystemTime::now().duration_since(std::time::UNIX_EPOCH).ok().map(|d| d.as_secs());
        s.update_status = Some(updater::Status { checks: true, downloads: false, ready: false, offered: true, last_check });
        cx.notify();
    });
    snap(cx, "mac-settings");
    let before = window.update(cx, |s, _, _| s.preferences).unwrap_or_default();
    click(cx, 530., 645.);
    check("the timeout segment changes the Super Agent limit", window.update(cx, |s, _, _| s.preferences.idle_minutes == 10).unwrap_or(false));
    let _ = window.update(cx, |s, _, _| s.preferences = before);
    key(cx, "escape");
    check("Escape dismisses Settings", window.update(cx, |s, _, _| s.sheet.is_none()).unwrap_or(false));
    snap(cx, "mac-update");
    let _ = window.update(cx, |s, window, cx| {
        s.update_status = None;
        s.check_updates(window, cx);
    });
    check("a build without Sparkle shows About", window.update(cx, |s, _, _| s.sheet == Some(ui::Sheet::About)).unwrap_or(false));
    snap(cx, "mac-about");
    key(cx, "escape");
    let wrong = markdown::selftest();
    if !wrong.is_empty() {
        println!("     markdown: {}", wrong.join(", "));
    }
    check("markdown is cut into the right blocks", wrong.is_empty());

    // A fork whose reviewed round is a rebase says so on its Review page, and its earlier notes are
    // marked; a fork that was never rebased shows no such lines.
    let rounds = window
        .update(cx, |s, _, _| {
            let world = s.shared().world.lock().unwrap_or_else(|e| e.into_inner());
            let read = |fork: &str| model::parse_review(&demo::review_text(&world, "atlas-api", fork));
            let (rebased, plain) = (read("quota"), read("search"));
            (rebased.reviewed.len(), rebased.notes.iter().filter(|n| n.contains("before the rebase")).count(), plain.reviewed.len())
        })
        .unwrap_or((0, 0, 9));
    check("a rebased fork's review names the round that passed and marks the notes written before it", rounds == (4, 1, 0));
    // The timeline's history is read from coop's own record of each loop stage.
    for (what, passed) in history::selfcheck() {
        check(what, passed);
    }
    // Drag the fourth project onto the first: it takes the place above it.
    {
        let names = |cx: &mut gpui::AsyncApp| {
            window
                .update(cx, |shell, _, _| {
                    shell.shared().world.lock().map(|w| w.projects.iter().map(|p| p.name.clone()).collect::<Vec<_>>()).unwrap_or_default()
                })
                .unwrap_or_default()
        };
        let before = names(cx);
        let (from, mid, to, modifiers) = (
            gpui::point(gpui::px(70.), gpui::px(626.)),
            gpui::point(gpui::px(74.), gpui::px(560.)),
            gpui::point(gpui::px(70.), gpui::px(426.)),
            Modifiers::default(),
        );
        send(
            cx,
            vec![
                PlatformInput::MouseMove(MouseMoveEvent { position: from, pressed_button: None, modifiers }),
                PlatformInput::MouseDown(MouseDownEvent {
                    button: MouseButton::Left,
                    position: from,
                    modifiers,
                    click_count: 1,
                    first_mouse: false,
                }),
            ],
        );
        send(cx, vec![PlatformInput::MouseMove(MouseMoveEvent { position: mid, pressed_button: Some(MouseButton::Left), modifiers })]);
        send(cx, vec![PlatformInput::MouseMove(MouseMoveEvent { position: to, pressed_button: Some(MouseButton::Left), modifiers })]);
        snap(cx, "project-drag");
        send(cx, vec![PlatformInput::MouseUp(MouseUpEvent { button: MouseButton::Left, position: to, modifiers, click_count: 1 })]);
        let after = names(cx);
        check(
            "a project row dragged onto another takes the place above it",
            before.len() >= 4 && after.first() == before.get(3) && after.get(1) == before.first(),
        );
        let _ = window.update(cx, |shell, _, cx| shell.move_project(&before[3], None, cx));
        check("a project moved to the end is last", names(cx) == before);
        let restored = window.update(cx, |shell, _, cx| {
            shell.shared().update(|w| {
                w.projects.push(model::Project { name: "parent".into(), path: "/parent".into(), ..Default::default() });
                w.projects.push(model::Project {
                    name: "child".into(),
                    path: "/child".into(),
                    worktree_of: "/parent".into(),
                    ..Default::default()
                });
            });
            shell.set_scope(Some("child".into()), None, cx);
            shell.remove_worktree("child", false, cx);
            let ok = shell.scope.project.as_deref() == Some("parent") && !shell.scope.has_project("child");
            shell.shared().update(|w| w.projects.retain(|p| p.name != "parent"));
            ok
        });
        check("removing the selected worktree returns to its parent", restored.unwrap_or(false) && names(cx) == before);
        let _ = window.update(cx, |shell, _, cx| shell.set_scope(None, None, cx));
    }
    click(cx, 988.0, 131.0);
    check("the Shipped today tile opens the Review page", state(cx).0 == Page::Review);
    key(cx, "cmd-1");
    click(cx, 1171.0, 754.0);
    snap(cx, "limit-row");
    check("an account's limit on the Overview opens the Accounts page", state(cx).0 == Page::Accounts);
    key(cx, "cmd-1");
    check("cmd-1 returns to the Overview", state(cx).0 == Page::Overview);
    // A long list keeps the rows it drew across a change of page, as it keeps its scroll place.
    let _ = window.update(cx, |shell, _, _| shell.rows_shown("column-selftest", 37, 100));
    key(cx, "cmd-3");
    key(cx, "cmd-1");
    let rows = window.update(cx, |shell, _, _| shell.rows_shown("column-selftest", 10, 100)).unwrap_or(0);
    check("a list keeps its drawn rows across a change of page", rows == 37);
    key(cx, "cmd-3");
    key(cx, "cmd-4");
    key(cx, "cmd-[");
    check("cmd-[ goes back to the page before", state(cx).0 == Page::Tasks);
    key(cx, "cmd-]");
    check("cmd-] goes forward again", state(cx).0 == Page::Review);
    // Dropping a card: a todo task is parked in the backlog, and an idea is promoted back.
    let place = |cx: &mut gpui::AsyncApp, id: &str| {
        let id = id.to_string();
        window
            .update(cx, |shell, _, _| {
                let world = shell.shared().world.lock().unwrap_or_else(|e| e.into_inner());
                world.projects.iter().find_map(|p| {
                    if p.backlog.iter().any(|t| t.id == id) {
                        Some("backlog")
                    } else if p.tasks.iter().any(|t| t.id == id && t.state == model::TaskState::Todo) {
                        Some("todo")
                    } else {
                        None
                    }
                })
            })
            .ok()
            .flatten()
    };
    let queued = window
        .update(cx, |shell, _, _| {
            let world = shell.shared().world.lock().unwrap_or_else(|e| e.into_inner());
            world
                .projects
                .iter()
                .find_map(|p| p.tasks.iter().find(|t| t.state == model::TaskState::Todo).map(|t| (p.name.clone(), t.id.clone())))
        })
        .ok()
        .flatten();
    if let Some((project, id)) = queued {
        let _ = window.update(cx, |shell, _, cx| shell.park(&project, &id, cx));
        check("a todo task dropped on the backlog is parked there", place(cx, &id) == Some("backlog"));
        let _ = window.update(cx, |shell, _, cx| shell.promote(&project, &id, cx));
        check("an idea dropped on Todo is promoted", place(cx, &id) == Some("todo"));
    } else {
        check("the simulated queue has a todo task to drag", false);
    }

    // The screenshot viewer: a before and after pair compares with before on the left, and
    // escape closes it.
    let _ = window.update(cx, |shell, _, cx| {
        shell.open_lightbox(vec!["/x/after-login.png".into(), "/x/other.png".into(), "/x/before-login.png".into()], 0, cx);
        shell.lightbox_compare(cx);
    });
    let sides = window.update(cx, |shell, _, _| shell.lightbox.as_ref().map(|v| (v.at, v.other))).ok().flatten();
    check("comparing an after picture puts its before on the left", sides == Some((2, Some(0))));
    // A screenshot drawn again under its name: opening the viewer again shows the new picture, not
    // the one GPUI decoded first.
    let redrawn = std::env::temp_dir().join(format!("coop-gui-redrawn-{}", std::process::id())).join("screenshots/view.png");
    let _ = std::fs::create_dir_all(redrawn.parent().unwrap_or(&redrawn));
    let loaded = |cx: &mut gpui::AsyncApp| {
        let source = gpui::Resource::Path(redrawn.clone().into());
        cx.update_window(any, |_, window, cx| {
            window.draw(cx).clear(cx);
            cx.fetch_asset::<gpui::ImgResourceLoader>(&source).and_then(Result::ok).map(|image| image.size(0))
        })
        .ok()
        .flatten()
        .map(|size| (i32::from(size.width), i32::from(size.height)))
    };
    // A tile decoded the picture before the viewer first saw it, then it was drawn again.
    let _ = image::RgbaImage::new(20, 10).save(&redrawn);
    for _ in 0..20 {
        if loaded(cx) == Some((20, 10)) {
            break;
        }
        cx.background_executor().timer(Duration::from_millis(100)).await;
    }
    let mut sizes = Vec::new();
    for (width, height) in [(40u32, 30u32), (60, 20)] {
        let _ = image::RgbaImage::new(width, height).save(&redrawn);
        // A later change time, as a picture drawn a moment later has.
        let later = std::time::SystemTime::now() + Duration::from_secs(sizes.len() as u64 * 5);
        let _ = std::fs::File::options().write(true).open(&redrawn).and_then(|f| f.set_modified(later));
        let open = redrawn.to_string_lossy().into_owned();
        let _ = window.update(cx, |shell, _, cx| shell.open_lightbox(vec![open], 0, cx));
        let mut size = None;
        for _ in 0..20 {
            size = loaded(cx);
            if size == Some((width as i32, height as i32)) {
                break;
            }
            cx.background_executor().timer(Duration::from_millis(100)).await;
        }
        sizes.push(size);
        let _ = window.update(cx, |shell, _, cx| shell.close_lightbox(cx));
    }
    let _ = std::fs::remove_dir_all(redrawn.parent().and_then(|p| p.parent()).unwrap_or(&redrawn));
    let shown = sizes == [Some((40, 30)), Some((60, 20))];
    check("a screenshot drawn again, also before the viewer first saw it, shows its new picture", shown);
    if !shown {
        println!("     loaded sizes: {sizes:?}");
    }
    // A task with two hundred files: the drawn list asks for a thumbnail of every file, not only
    // of the first 24, so later rows fill in without a reload.
    let many = std::env::temp_dir().join(format!("coop-gui-files-{}", std::process::id()));
    let _ = std::fs::create_dir_all(&many);
    let files: Vec<model::Artifact> = (0..200)
        .map(|i| {
            let path = many.join(format!("note-{i:03}.txt"));
            let _ = std::fs::write(&path, "a note\n");
            model::Artifact::read(&path.to_string_lossy().into_owned())
        })
        .collect();
    let _ = window.update(cx, |shell, _, cx| shell.open_task_titled("Store API keys hashed", cx));
    let mut asked = 0;
    for _ in 0..50 {
        // Set again each time: the open task's own files, read again, would replace them.
        let _ = window.update(cx, |shell, _, _| {
            if let Some(docs) = shell.docs.as_mut() {
                docs.files = files.clone();
            }
        });
        let _ = cx.update_window(any, |_, window, cx| window.draw(cx).clear(cx));
        cx.background_executor().timer(Duration::from_millis(200)).await;
        asked = window.update(cx, |shell, _, _| files.iter().filter(|f| shell.thumbs.contains_key(&f.path)).count()).unwrap_or(0);
        if asked == files.len() {
            break;
        }
    }
    let _ = window.update(cx, |shell, _, cx| {
        shell.thumb_queue.clear();
        shell.close_task(cx);
    });
    let _ = std::fs::remove_dir_all(&many);
    check("a long file list asks for a thumbnail of every file", asked == files.len());
    if asked != files.len() {
        println!("     thumbnails asked for: {asked}");
    }
    // A view's folder: before.png, then numbered results. A result is compared with before.
    let folder: Vec<String> = [
        "/t/screenshots/login/before.png",
        "/t/screenshots/login/v1.png",
        "/t/screenshots/login/v10.png",
        "/t/screenshots/login/v2.png",
        "/t/screenshots/wide.png",
    ]
    .map(String::from)
    .to_vec();
    let (views, alone) = model::shot_views(&folder);
    check(
        "a view's folder reads as before and its results in number order",
        views.len() == 1
            && views[0].what == "login"
            && views[0].before.as_deref() == Some("/t/screenshots/login/before.png")
            && views[0].versions.last().map(String::as_str) == Some("/t/screenshots/login/v10.png")
            && alone == vec!["/t/screenshots/wide.png".to_string()],
    );
    let _ = window.update(cx, |shell, _, cx| {
        shell.open_lightbox(views[0].all(), 3, cx);
        shell.lightbox_compare(cx);
    });
    let sides = window.update(cx, |shell, _, _| shell.lightbox.as_ref().and_then(|v| v.pair())).ok().flatten();
    check(
        "the current result is compared with the picture from before",
        sides == Some(("/t/screenshots/login/before.png".to_string(), "/t/screenshots/login/v10.png".to_string())),
    );
    // Opening a picture marks it seen, comparing marks the picture beside it, and a picture drawn
    // again is new. The simulated world writes no marks to the person's own state.
    let store = live::state_dir().join("seen.txt");
    let login = std::env::temp_dir().join(format!("coop-gui-seen-{}/2026-12-14-a-task/screenshots/login", std::process::id()));
    let _ = std::fs::create_dir_all(&login);
    let named = |name: &str| login.join(name).to_string_lossy().into_owned();
    let (before, first, second) = (named("before.png"), named("v1.png"), named("v2.png"));
    for p in [&before, &first, &second] {
        let _ = std::fs::write(p, p.as_bytes());
    }
    let marked = |cx: &mut gpui::AsyncApp, p: &str| {
        window.update(cx, |shell, _, _| model::shot_key(p).is_some_and(|k| shell.seen.contains(&k))).unwrap_or(false)
    };
    let set = vec![before.clone(), first.clone(), second.clone()];
    let _ = window.update(cx, |shell, _, cx| {
        shell.close_lightbox(cx);
        shell.open_lightbox(set, 1, cx);
    });
    check("opening a picture marks it seen, and only it", marked(cx, &first) && !marked(cx, &before) && !marked(cx, &second));
    let _ = window.update(cx, |shell, _, cx| shell.lightbox_compare(cx));
    check("comparing a picture marks the picture beside it seen", marked(cx, &before) && !marked(cx, &second));
    let made: Vec<String> = [&before, &first].into_iter().filter_map(|p| model::shot_key(p)).collect();
    let later = std::time::SystemTime::now() + Duration::from_secs(5);
    let _ = std::fs::write(&first, b"drawn again").and_then(|()| std::fs::File::options().write(true).open(&first)?.set_modified(later));
    check("a picture drawn again after it was opened is new", !marked(cx, &first));
    let _ = window.update(cx, |shell, _, cx| shell.close_lightbox(cx));
    let _ = std::fs::remove_dir_all(login.ancestors().nth(2).unwrap_or(&login));
    // A mark is saved off the window's thread: give a save time to land before looking for it.
    cx.background_executor().timer(Duration::from_millis(500)).await;
    let kept = model::read_seen(&store);
    check("simulated marks stay out of the person's seen.txt", made.len() == 2 && !kept.iter().any(|k| made.contains(k)));
    // An agent's `screens` offer opens the Screens view on the tasks it names, in its order, and
    // stays pressable: it only opens a view.
    let picture = std::env::temp_dir().join(format!("coop-gui-offer-{}/t/screenshots/v1.png", std::process::id()));
    let _ = std::fs::create_dir_all(picture.parent().unwrap_or(&picture));
    let _ = std::fs::write(&picture, b"picture");
    let named = window
        .update(cx, |shell, _, _| {
            let mut named = None;
            shell.shared().update(|w| {
                let Some(p) = w.projects.iter_mut().find(|p| p.tasks.iter().any(|t| t.state == model::TaskState::Done)) else { return };
                let Some(t) = p.tasks.iter_mut().find(|t| t.state == model::TaskState::Done) else { return };
                let path = picture.to_string_lossy().into_owned();
                t.more.shots = vec![model::Shot { key: model::shot_key(&path), path }];
                named = Some((p.path.clone(), p.name.clone(), t.id.clone()));
            });
            named
        })
        .ok()
        .flatten();
    let _ = cx.update_window(any, |_, window, cx| window.draw(cx).clear(cx));
    if let Some((dir, project, id)) = named {
        let key = (usize::MAX, 0, 0);
        let _ = window.update(cx, |shell, _, cx| shell.take_offer(key, &dir, "screens", &format!("{id} 2026-01-01-missing"), cx));
        let opened = window
            .update(cx, |shell, _, _| {
                shell.task_group == model::TaskGroup::Screens
                    && shell.screens_pick == Some(vec![(project.clone(), id.clone()), (project.clone(), "2026-01-01-missing".to_string())])
                    && !shell.offers_taken.contains(&key)
            })
            .unwrap_or(false);
        check("an agent's screens offer opens those tasks' screenshots and can be pressed again", opened);
        // A task's title in the Screens view opens its panel, clicked where the view laid it out.
        let _ = window.update(cx, |shell, _, cx| {
            shell.screens_pick = None;
            shell.screens_show_seen = true;
            shell.close_task(cx);
        });
        let _ = cx.update_window(any, |_, window, cx| window.draw(cx).clear(cx));
        let head = window
            .update(cx, |shell, _, _| {
                let feed = shell.scroll("screens-feed").handle;
                feed.bounds_for_item(0).map(|b| b.origin + feed.offset())
            })
            .ok()
            .flatten();
        if let Some(at) = head {
            click(cx, f32::from(at.x) + 40., f32::from(at.y) + 26.);
        }
        let opened = window.update(cx, |shell, _, _| shell.task == Some((project.clone(), id.clone()))).unwrap_or(false);
        check("a task's title in the Screens view opens its panel", head.is_some() && opened);
        // The line under the title opens it too.
        let _ = window.update(cx, |shell, _, cx| shell.close_task(cx));
        let _ = cx.update_window(any, |_, window, cx| window.draw(cx).clear(cx));
        if let Some(at) = head {
            click(cx, f32::from(at.x) + 40., f32::from(at.y) + 50.);
        }
        let opened = window.update(cx, |shell, _, _| shell.task == Some((project.clone(), id.clone()))).unwrap_or(false);
        check("the date line under a task's title in the Screens view opens its panel", opened);
        // A task whose pictures were all opened stays in the Screens view until the person leaves it.
        let key = model::shot_key(&picture.to_string_lossy());
        let listed = |cx: &mut gpui::AsyncApp| {
            window
                .update(cx, |shell, _, _| {
                    let new = key.as_ref().map_or(0, |k| usize::from(!shell.seen.contains(k)));
                    views::tasks::listed_in_screens(shell, &project, &id, new)
                })
                .unwrap_or(false)
        };
        let _ = window.update(cx, |shell, _, cx| {
            shell.close_task(cx);
            shell.screens_show_seen = false;
        });
        let _ = cx.update_window(any, |_, window, cx| window.draw(cx).clear(cx));
        let _ = window.update(cx, |shell, _, cx| shell.mark_seen(key.clone(), cx));
        let _ = cx.update_window(any, |_, window, cx| window.draw(cx).clear(cx));
        let stays = key.is_some() && listed(cx);
        let _ = window.update(cx, |shell, _, cx| {
            shell.task_group = model::TaskGroup::State;
            cx.notify();
        });
        let _ = cx.update_window(any, |_, window, cx| window.draw(cx).clear(cx));
        check("a task whose screenshots were all opened stays in the Screens view until it is left", stays && !listed(cx));
        // A task listed only by Show seen goes when Show seen is turned off.
        let shown = |cx: &mut gpui::AsyncApp, all: bool| {
            let _ = window.update(cx, |shell, _, cx| {
                (shell.task_group, shell.screens_show_seen) = (model::TaskGroup::Screens, all);
                cx.notify();
            });
            let _ = cx.update_window(any, |_, window, cx| window.draw(cx).clear(cx));
        };
        shown(cx, true);
        let with_seen = listed(cx);
        shown(cx, false);
        check("a seen task that Show seen listed leaves the Screens view when Show seen is turned off", with_seen && !listed(cx));
        // A comment on a picture opened from the Screens view goes to the Super agent of the
        // task's project and names the task; a second picture named alike gets a number.
        let other = picture.parent().and_then(|d| d.parent()).and_then(|d| d.parent()).map(|d| d.join("u/screenshots/v1.png"));
        let other = other.filter(|o| std::fs::create_dir_all(o.parent().unwrap_or(o)).and_then(|()| std::fs::write(o, b"other")).is_ok());
        let note = |cx: &mut gpui::AsyncApp, task: &str, path: &std::path::Path| {
            let (task, path) = (task.to_string(), path.to_string_lossy().into_owned());
            let _ = window.update(cx, |shell, _, cx| {
                shell.open_screen(&project, &task, vec![path], 0, cx);
                if let Some(view) = shell.lightbox.as_mut() {
                    view.noting = true;
                    view.mark = Some((10., 10., 40., 30.));
                }
                shell.shot_input.update(cx, |i, cx| i.set_text("the chip is cut off", cx));
                shell.send_shot_note(cx);
            });
        };
        let had_thread = window.update(cx, |shell, _, _| shell.project_threads.contains_key(&project)).unwrap_or(true);
        note(cx, &id, &picture);
        if let Some(o) = &other {
            note(cx, "2026-12-14-another", o);
        }
        let sent = window
            .update(cx, |shell, _, cx| {
                let text = shell.agent_input.read(cx).text();
                shell.agent_open.as_deref() == Some(project.as_str())
                    && text.contains(&format!("[@v1.png] of task {id}: the area"))
                    && text.contains("[@v1-2.png] of task 2026-12-14-another: the area")
                    && shell.agent_files.len() == 2
            })
            .unwrap_or(false);
        check("a comment from the Screens view goes to the Super agent, names its task, and same-named pictures both attach", sent);
        let _ = window.update(cx, |shell, _, cx| {
            shell.close_lightbox(cx);
            shell.agent_input.update(cx, |i, cx| i.set_text("", cx));
            shell.agent_files.clear();
            shell.ask_agent(cx);
            // Its "Added to …" note would cover the window's bottom for the checks after.
            shell.toast = None;
            if !had_thread {
                shell.project_threads.remove(&project);
            }
        });
        if let Some(o) = &other {
            let _ = std::fs::remove_dir_all(o.parent().and_then(|d| d.parent()).unwrap_or(o));
        }
        // Every task's tiles open its own pictures: tiles are named alike from one task to the next.
        let second = picture.ancestors().nth(3).map(|d| d.join("w/screenshots/v1.png"));
        let second = second.filter(|s| std::fs::create_dir_all(s.parent().unwrap_or(s)).and_then(|()| std::fs::write(s, b"second")).is_ok());
        let given = window
            .update(cx, |shell, _, cx| {
                let path = second.as_ref()?.to_string_lossy().into_owned();
                let mut given = None;
                shell.shared().update(|w| {
                    let mut done = w.projects.iter_mut().flat_map(|p| p.tasks.iter_mut());
                    let Some(t) = done.find(|t| t.state == model::TaskState::Done && t.more.shots.is_empty()) else { return };
                    t.more.shots = vec![model::Shot { key: model::shot_key(&path), path }];
                    given = Some(t.id.clone());
                });
                (shell.task_group, shell.screens_show_seen) = (model::TaskGroup::Screens, true);
                shell.close_task(cx);
                cx.notify();
                given
            })
            .ok()
            .flatten();
        let mut opened = Vec::new();
        for item in 0..2 {
            let _ = cx.update_window(any, |_, window, cx| window.draw(cx).clear(cx));
            let at = window.update(cx, |shell, _, _| {
                let feed = shell.scroll("screens-feed").handle;
                feed.bounds_for_item(item).map(|b| b.origin + feed.offset())
            });
            if let Ok(Some(at)) = at {
                click(cx, f32::from(at.x) + 60., f32::from(at.y) + 180.);
            }
            opened.push(window.update(cx, |shell, _, cx| {
                let shots = shell.lightbox.as_ref().map(|v| v.shots.clone());
                shell.close_lightbox(cx);
                shots
            }));
        }
        let apart = matches!(&opened[..], [Ok(Some(a)), Ok(Some(b))] if a != b);
        check("a click on a task's picture in the Screens view opens that task's pictures, not the next one's", given.is_some() && apart);
        if !apart {
            println!("      opened {opened:?}");
        }
        let _ = window.update(cx, |shell, _, _| {
            shell.shared().update(|w| {
                let mut tasks = w.projects.iter_mut().flat_map(|p| p.tasks.iter_mut());
                if let Some(t) = given.as_ref().and_then(|id| tasks.find(|t| t.id == *id)) {
                    t.more.shots.clear();
                }
            });
        });
        let _ = window.update(cx, |shell, _, cx| {
            shell.close_task(cx);
            shell.screens_show_seen = false;
            shell.screens_pick = None;
            shell.task_group = model::TaskGroup::State;
            cx.notify();
        });
    } else {
        check("the simulated world has a finished task to show screenshots of", false);
    }
    let _ = std::fs::remove_dir_all(picture.ancestors().nth(3).unwrap_or(&picture));
    // Scrolled through sixty tasks' screenshots, the Screens view keeps decoded only the
    // thumbnails of the rows near its view: the first rows' let go of theirs once scrolled past.
    let scratch = std::env::temp_dir().join(format!("coop-gui-scroll-{}", std::process::id()));
    let _ = std::fs::create_dir_all(&scratch);
    let mut added: Vec<String> = Vec::new();
    let thumbs: Vec<std::path::PathBuf> = window
        .update(cx, |shell, _, _| {
            let small = image::RgbaImage::from_pixel(64, 40, image::Rgba([40, 90, 140, 255]));
            let mut made = Vec::new();
            shell.shared().update(|w| {
                // The simulated world gets sixty more finished tasks, taken away again below.
                let before = w.projects.first().map_or(0, |p| p.tasks.len());
                demo::add_finished(w, 60);
                added = w.projects.first().map(|p| p.tasks.iter().skip(before).map(|t| t.id.clone()).collect()).unwrap_or_default();
                let done = w.projects.iter_mut().flat_map(|p| p.tasks.iter_mut()).filter(|t| t.state == model::TaskState::Done);
                for (i, t) in done.take(60).enumerate() {
                    t.more.shots = ["before-view", "after-view"]
                        .iter()
                        .map(|name| {
                            let path = scratch.join(format!("t{i}/screenshots/{name}.png"));
                            let _ = std::fs::create_dir_all(path.parent().unwrap_or(&path));
                            let _ = small.save(&path);
                            let path = path.to_string_lossy().into_owned();
                            model::Shot { key: model::shot_key(&path), path }
                        })
                        .collect();
                    made.extend(t.more.shots.clone());
                }
            });
            made.iter()
                .enumerate()
                .map(|(i, shot)| {
                    let thumb = scratch.join(format!("thumb-{i}.png"));
                    let _ = small.save(&thumb);
                    let modified = shot.key.as_deref().and_then(model::shot_modified);
                    shell.thumbs.insert(shot.path.clone(), (modified, ui::Thumb::Made(thumb.clone())));
                    thumb
                })
                .collect()
        })
        .unwrap_or_default();
    let _ = window.update(cx, |shell, _, cx| {
        shell.close_task(cx);
        (shell.task_group, shell.screens_show_seen, shell.screens_pick) = (model::TaskGroup::Screens, true, None);
        shell.scroll("screens-feed").handle.set_offset(point(px(0.), px(0.)));
        cx.notify();
    });
    let _ = cx.update_window(any, |_, window, cx| window.draw(cx).clear(cx));
    // Which thumbnails GPUI holds (loading or decoded), and how many tiles the view counts as drawn.
    let held = |cx: &mut gpui::AsyncApp| {
        window
            .update(cx, |shell, _, cx| {
                #[cfg(feature = "shots")]
                let held: Vec<std::path::PathBuf> =
                    thumbs.iter().filter(|t| gpui::ImageSource::from((*t).clone()).is_asset_cached(cx)).cloned().collect();
                #[cfg(not(feature = "shots"))]
                let held: Vec<std::path::PathBuf> = { let _ = cx; Vec::new() };
                (held, shell.drawn_thumbs.borrow().count())
            })
            .unwrap_or_default()
    };
    let (top, _) = held(cx);
    // To the end, a view's height at a time, as a wheel does: the list grows a page as its end nears.
    // The most tiles one frame drew on the way, page-ins included.
    let mut most = 0;
    for _ in 0..400 {
        let end = window
            .update(cx, |shell, _, cx| {
                let feed = shell.scroll("screens-feed").handle;
                let (at, max) = (-feed.offset().y, feed.max_offset().y);
                feed.set_offset(point(px(0.), -(at + feed.bounds().size.height).min(max)));
                cx.notify();
                at >= max && feed.children_count() > 60
            })
            .unwrap_or(true);
        let _ = cx.update_window(any, |_, window, cx| window.draw(cx).clear(cx));
        most = most.max(window.update(cx, |shell, _, _| shell.drawn_thumbs.borrow().count()).unwrap_or(0));
        if end {
            break;
        }
    }
    let _ = cx.update_window(any, |_, window, cx| window.draw(cx).clear(cx));
    let (bottom, drawn) = held(cx);
    let freed = !top.is_empty() && top.iter().all(|t| !bottom.contains(t));
    let bounded = !bottom.is_empty() && bottom.len() <= 40 && drawn <= 40 && most <= 40;
    check("the Screens view lets go of the thumbnails of rows scrolled far past", cfg!(not(feature = "shots")) || (freed && bounded));
    if cfg!(feature = "shots") && !(freed && bounded) {
        println!("     held at the top {}, at the end {}, drawn {drawn}, at most {most}, of {}", top.len(), bottom.len(), thumbs.len());
    }
    let _ = window.update(cx, |shell, _, cx| {
        shell.shared().update(|w| {
            for t in w.projects.iter_mut().flat_map(|p| p.tasks.iter_mut()) {
                t.more.shots.retain(|s| !s.path.starts_with(&*scratch.to_string_lossy()));
            }
            if let Some(p) = w.projects.first_mut() {
                p.tasks.retain(|t| !added.contains(&t.id));
                p.recount();
            }
        });
        for shot in thumbs.iter() {
            gpui::ImageSource::from(shot.clone()).remove_asset(cx);
        }
        shell.thumbs.retain(|path, _| !path.starts_with(&*scratch.to_string_lossy()));
        (shell.task_group, shell.screens_show_seen) = (model::TaskGroup::State, false);
        cx.notify();
    });
    let _ = std::fs::remove_dir_all(&scratch);
    // Two pictures that differ in two places far apart, one of them two marks close together.
    let dir = std::env::temp_dir().join(format!("coop-gui-diff-{}", std::process::id()));
    let _ = std::fs::create_dir_all(&dir);
    let mut one = image::RgbaImage::from_pixel(400, 300, image::Rgba([20, 20, 20, 255]));
    let (pa, pb) = (dir.join("a.png"), dir.join("b.png"));
    let _ = one.save(&pa);
    for (x0, y0) in [(40u32, 30u32), (52, 30), (300, 220)] {
        for y in y0..y0 + 8 {
            for x in x0..x0 + 8 {
                one.put_pixel(x, y, image::Rgba([240, 240, 240, 255]));
            }
        }
    }
    let _ = one.save(&pb);
    let found = views::lightbox::compare(&pa.to_string_lossy(), &pb.to_string_lossy()).map(|m| m.regions);
    check(
        "a comparison finds each change as one box",
        found == Ok(vec![(40, 28, 20, 12), (300, 220, 8, 8)])
            || found.as_ref().is_ok_and(|r| r.len() == 2 && r[0].0 <= 40 && r[0].0 + r[0].2 >= 60 && r[1].0 <= 300 && r[1].1 <= 220),
    );
    let same = views::lightbox::compare(&pa.to_string_lossy(), &pa.to_string_lossy()).map(|m| m.regions.len());
    check("the same picture twice has no change", same == Ok(0));
    let _ = std::fs::remove_dir_all(&dir);
    check(
        "a run's target joins the agent, model, effort and account",
        model::run_spec("codex", Some("gpt-6-astra"), Some("high"), Some("personal")) == "codex:gpt-6-astra/high@personal"
            && model::run_spec("claude", None, Some("low"), None) == "claude/low"
            && model::run_spec("grok", None, None, None) == "grok",
    );
    let listed = model::parse_models(
        "Refreshing…\nClaude\n  sonnet · opus\n\nCodex\n  gpt-6.2-sol · gpt-6.2-astra\n  gpt-6-luna\n\nStart Claude with a model\n  → coop claude:opus\n",
    );
    check(
        "the model list is read per agent",
        listed.get("claude") == Some(&vec!["sonnet".to_string(), "opus".to_string()])
            && listed.get("codex").map(Vec::len) == Some(3)
            && listed.len() == 2,
    );
    // Picking tasks together: two picks show the selection, Escape drops it, one run takes both.
    let todo: Vec<(String, String)> = window
        .update(cx, |shell, _, _| {
            let world = shell.shared().world.lock().unwrap_or_else(|e| e.into_inner());
            world
                .projects
                .iter()
                .map(|p| {
                    p.tasks
                        .iter()
                        .filter(|t| t.state == model::TaskState::Todo)
                        .take(2)
                        .map(|t| (p.name.clone(), t.id.clone()))
                        .collect::<Vec<_>>()
                })
                .find(|v| v.len() == 2)
                .unwrap_or_default()
        })
        .unwrap_or_default();
    if todo.len() == 2 {
        let _ = window.update(cx, |shell, _, cx| {
            shell.close_lightbox(cx);
            shell.open_task(&todo[0].0, &todo[0].1, cx);
            shell.pick_task(&todo[1].0, &todo[1].1, cx);
        });
        check(
            "a command-click on a second task selects both",
            window.update(cx, |shell, _, _| shell.picked == todo && shell.task.is_none()).unwrap_or(false),
        );
        key(cx, "escape");
        check("escape drops the selection", window.update(cx, |shell, _, _| shell.picked.is_empty()).unwrap_or(false));
        // A selection moves to the backlog and back as one.
        let places = |window: &gpui::WindowHandle<ui::Shell>, cx: &mut gpui::AsyncApp| {
            window
                .update(cx, |shell, _, _| {
                    let world = shell.shared().world.lock().unwrap_or_else(|e| e.into_inner());
                    todo.iter()
                        .map(|(p, id)| {
                            world
                                .project(p)
                                .map(|p| {
                                    (
                                        p.backlog.iter().any(|t| t.id == *id),
                                        p.tasks.iter().any(|t| t.id == *id && t.state == model::TaskState::Todo),
                                    )
                                })
                                .unwrap_or_default()
                        })
                        .collect::<Vec<_>>()
                })
                .unwrap_or_default()
        };
        // What is typed for a task and not sent waits for it while another task is open.
        let kept = window
            .update(cx, |shell, _, cx| {
                shell.open_task(&todo[0].0, &todo[0].1, cx);
                shell.thread_input.update(cx, |i, cx| i.set_text("half a thought", cx));
                shell.open_task(&todo[1].0, &todo[1].1, cx);
                let other = shell.thread_input.read(cx).text().to_string();
                shell.open_task(&todo[0].0, &todo[0].1, cx);
                let back = shell.thread_input.read(cx).text().to_string();
                shell.thread_input.update(cx, |i, cx| i.set_text("", cx));
                shell.close_task(cx);
                (other, back)
            })
            .unwrap_or_default();
        check("an unsent message waits for its task", kept == (String::new(), "half a thought".to_string()));
        // For a picture: two picked cards held by the pointer are a stack.
        if std::env::var("COOP_GUI_SNAPS").is_ok() {
            let _ = window.update(cx, |shell, _, cx| {
                shell.pick_task(&todo[0].0, &todo[0].1, cx);
                shell.pick_task(&todo[1].0, &todo[1].1, cx);
            });
            send(cx, Vec::new());
            let (from, mid, to, modifiers) = (
                gpui::point(gpui::px(400.), gpui::px(830.)),
                gpui::point(gpui::px(430.), gpui::px(790.)),
                gpui::point(gpui::px(560.), gpui::px(560.)),
                Modifiers::default(),
            );
            send(
                cx,
                vec![
                    PlatformInput::MouseMove(MouseMoveEvent { position: from, pressed_button: None, modifiers }),
                    PlatformInput::MouseDown(MouseDownEvent {
                        button: MouseButton::Left,
                        position: from,
                        modifiers,
                        click_count: 1,
                        first_mouse: false,
                    }),
                ],
            );
            send(cx, vec![PlatformInput::MouseMove(MouseMoveEvent { position: mid, pressed_button: Some(MouseButton::Left), modifiers })]);
            send(cx, vec![PlatformInput::MouseMove(MouseMoveEvent { position: to, pressed_button: Some(MouseButton::Left), modifiers })]);
            snap(cx, "card-stack");
            send(cx, vec![PlatformInput::MouseUp(MouseUpEvent { button: MouseButton::Left, position: to, modifiers, click_count: 1 })]);
            let _ = window.update(cx, |shell, _, cx| {
                shell.picked.clear();
                cx.notify();
            });
            send(cx, Vec::new());
        }
        let _ = window.update(cx, |shell, _, cx| {
            shell.pick_task(&todo[0].0, &todo[0].1, cx);
            shell.pick_task(&todo[1].0, &todo[1].1, cx);
            shell.move_picked(true, cx);
        });
        check(
            "a selection moves to the backlog together",
            places(&window, cx) == vec![(true, false); 2] && window.update(cx, |shell, _, _| shell.picked.is_empty()).unwrap_or(false),
        );
        let _ = window.update(cx, |shell, _, cx| {
            shell.pick_task(&todo[0].0, &todo[0].1, cx);
            shell.pick_task(&todo[1].0, &todo[1].1, cx);
            // Dropping one picked card on Todo takes the other with it.
            shell.drop_card(&todo[0].0, &todo[0].1, false, cx);
        });
        check("a picked card dropped on todo takes the selection with it", places(&window, cx) == vec![(false, true); 2]);
        let _ = window.update(cx, |shell, _, cx| {
            shell.pick_task(&todo[0].0, &todo[0].1, cx);
            shell.pick_task(&todo[1].0, &todo[1].1, cx);
            shell.run_picked(true, cx);
        });
        let started = window
            .update(cx, |shell, _, _| {
                let world = shell.shared().world.lock().unwrap_or_else(|e| e.into_inner());
                todo.iter()
                    .all(|(p, id)| world.project(p).and_then(|p| p.find_task(id)).is_some_and(|t| t.state == model::TaskState::InProgress))
            })
            .unwrap_or(false);
        check("one run takes every selected task", started);
    } else {
        check("the demo has two todo tasks to select", false);
    }
    // A picture with no named pair is not compared with whatever file comes next: the person picks.
    let _ = window.update(cx, |shell, _, cx| {
        shell.open_lightbox(vec!["/x/after-login.png".into(), "/x/other.png".into(), "/x/before-login.png".into()], 1, cx);
        shell.lightbox_compare(cx);
    });
    let asks = window.update(cx, |shell, _, _| shell.lightbox.as_ref().map(|v| (v.picking, v.other))).ok().flatten();
    check("a picture with no named pair asks which one to compare with", asks == Some((true, None)));
    let _ = window.update(cx, |shell, _, cx| shell.lightbox_pick(2, cx));
    let picked = window.update(cx, |shell, _, _| shell.lightbox.as_ref().map(|v| (v.picking, v.other))).ok().flatten();
    check("the picked picture becomes the other side", picked == Some((false, Some(2))));
    key(cx, "escape");
    check("escape closes the screenshot viewer", window.update(cx, |shell, _, _| shell.lightbox.is_none()).unwrap_or(false));

    // All projects opens the pending network requests in the header.
    // Menu order: ledger, orbit-web, dispatch.
    let _ = window.update(cx, |shell, _, cx| {
        shell.scope = Default::default();
        shell.go(Page::Network, cx);
    });
    send(cx, vec![]);
    click(cx, 1356., 36.);
    click(cx, 1356., 133.);
    let opened = window.update(cx, |shell, _, _| (shell.approval.clone(), shell.scope.project.clone())).unwrap_or_default();
    check("the Network header opens the selected project's access request", opened == (Some("orbit-web".into()), Some("orbit-web".into())));
    let _ = window.update(cx, |shell, _, cx| {
        shell.close_approval(cx);
        shell.scope = Default::default();
    });
    // A project whose services have no rules is a row too, first as atlas-api is listed first, and
    // its Review opens coop's offer to add them.
    let _ = window.update(cx, |shell, _, cx| {
        shell.demo.update(|w| demo::services_need_rules(w, "atlas-api"));
        shell.go(Page::Network, cx);
    });
    send(cx, vec![]);
    click(cx, 1356., 36.);
    click(cx, 1356., 84.);
    cx.background_executor().timer(Duration::from_millis(200)).await;
    let offered = window
        .update(cx, |shell, _, _| {
            let question = shell.approve.as_ref().and_then(|s| s.review().question).unwrap_or_default();
            shell.approval.as_deref() == Some("atlas-api") && question.starts_with("Add these rules")
        })
        .unwrap_or(false);
    check("the Network menu opens the offer to add missing service rules", offered);
    // Settled outside the panel, so a click that opened another request leaves it waiting. atlas-api
    // keeps the two service rules the offer adds; no later check reads them.
    let _ = window.update(cx, |shell, _, cx| {
        shell.close_approval(cx);
        shell.demo.update(|w| demo::approve(w, "atlas-api"));
        shell.scope = Default::default();
    });

    // The approval panel: it shows coop's review and waits; a yes clears the request.
    let _ = window.update(cx, |shell, _, cx| shell.open_approval("ledger", cx));
    cx.background_executor().timer(Duration::from_millis(200)).await;
    let asked = window
        .update(cx, |shell, _, _| {
            shell.approve.as_ref().map(|s| (s.review().question.is_some(), s.review().parts.len())).unwrap_or_default()
        })
        .unwrap_or_default();
    check("an open request shows coop's review and its question", asked.0 && asked.1 >= 3);
    let waiting = |cx: &mut gpui::AsyncApp| {
        window
            .update(cx, |shell, _, _| {
                let world = shell.shared().world.lock().unwrap_or_else(|e| e.into_inner());
                world.project("ledger").and_then(|p| p.policy.as_ref()).is_some_and(|p| p.pending.is_some())
            })
            .unwrap_or(false)
    };
    check("a request nobody answered still waits", waiting(cx));
    let _ = window.update(cx, |shell, _, cx| shell.answer_approval(true, cx));
    cx.background_executor().timer(Duration::from_millis(300)).await;
    check("approving in the panel settles the request", !waiting(cx));
    let _ = window.update(cx, |shell, _, cx| {
        shell.close_approval(cx);
        shell.scope = Default::default();
    });

    // Services with no rules: coop's offer to add them is answered in the panel, not a terminal.
    let _ = window.update(cx, |shell, _, cx| {
        shell.demo.update(|w| demo::services_need_rules(w, "orbit-web"));
        shell.open_approval("orbit-web", cx);
    });
    cx.background_executor().timer(Duration::from_millis(200)).await;
    let offer = window
        .update(cx, |shell, _, _| {
            shell.approve.as_ref().map(|s| s.review()).map(|r| (r.question.unwrap_or_default(), r.yes, r.parts.iter().any(|p| p.rows.len() == 2)))
        })
        .ok()
        .flatten()
        .unwrap_or_default();
    check(
        "missing service rules open coop's offer in the panel",
        offer.0.starts_with("Add these rules") && offer.1 == "Add and approve" && offer.2,
    );
    let stuck = |cx: &mut gpui::AsyncApp| {
        window
            .update(cx, |shell, _, _| {
                let world = shell.shared().world.lock().unwrap_or_else(|e| e.into_inner());
                world.project("orbit-web").and_then(|p| p.policy.as_ref()).is_some_and(|p| p.services_need_rules)
            })
            .unwrap_or(false)
    };
    let _ = window.update(cx, |shell, _, cx| shell.answer_approval(true, cx));
    cx.background_executor().timer(Duration::from_millis(300)).await;
    check("adding the offered rules unblocks the services", !stuck(cx));
    let _ = window.update(cx, |shell, _, cx| {
        shell.close_approval(cx);
        shell.scope = Default::default();
    });

    // MCP servers and dependencies nobody approved: the panel lists them and one Approve saves both.
    let _ = window.update(cx, |shell, _, cx| {
        shell.demo.update(|w| demo::unapproved(w, "orbit-web"));
        shell.open_approval("orbit-web", cx);
    });
    cx.background_executor().timer(Duration::from_millis(200)).await;
    let listed = window
        .update(cx, |shell, _, _| {
            shell.approve.as_ref().map(|s| s.review()).map(|r| {
                let titles: Vec<String> = r.parts.iter().filter(|p| !p.rows.is_empty()).map(|p| p.title.clone()).collect();
                (r.question.unwrap_or_default(), titles)
            })
        })
        .ok()
        .flatten()
        .unwrap_or_default();
    check(
        "unapproved MCP servers and dependencies open in the panel",
        listed.0 == "Approve all of the above for this project?" && listed.1 == ["Dependencies", "MCP servers"],
    );
    let unapproved = |cx: &mut gpui::AsyncApp| {
        window
            .update(cx, |shell, _, _| {
                let world = shell.shared().world.lock().unwrap_or_else(|e| e.into_inner());
                world.project("orbit-web").is_some_and(|p| !p.unapproved.is_empty())
            })
            .unwrap_or(true)
    };
    let _ = window.update(cx, |shell, _, cx| shell.answer_approval(true, cx));
    cx.background_executor().timer(Duration::from_millis(300)).await;
    check("approving them in the panel settles them", !unapproved(cx));
    let _ = window.update(cx, |shell, _, cx| {
        shell.close_approval(cx);
        shell.scope = Default::default();
    });

    // A fork's own request opens in the same panel, reviewed in the fork's folder, never a console.
    let parent_request = |cx: &mut gpui::AsyncApp| {
        window
            .update(cx, |shell, _, _| {
                let world = shell.shared().world.lock().unwrap_or_else(|e| e.into_inner());
                world.project("orbit-web").and_then(|p| p.policy.as_ref()).map(|p| p.pending.is_some())
            })
            .ok()
            .flatten()
    };
    let before = parent_request(cx);
    let fork = window
        .update(cx, |shell, _, cx| {
            let dirs = {
                let world = shell.shared().world.lock().unwrap_or_else(|e| e.into_inner());
                world.project("orbit-web").and_then(|p| Some((p.path.clone(), p.forks.iter().find(|f| f.name == "calendar")?.path.clone())))
            };
            let (origin, dir) = dirs?;
            let consoles = shell.consoles.len();
            shell.run_coop_fix(&origin, &dir, &["coop".into(), "approve".into()], cx);
            let review = shell.approve.as_ref().map(|s| s.review()).unwrap_or_default();
            Some((shell.approval_fork.clone() == Some(("calendar".into(), dir)), review.question, shell.consoles.len() == consoles))
        })
        .ok()
        .flatten();
    check(
        "a fork's access request opens in the panel for the fork's folder",
        fork.as_ref().is_some_and(|(dir, question, no_console)| *dir && question.is_some() && *no_console),
    );
    let _ = window.update(cx, |shell, _, cx| shell.answer_approval(true, cx));
    cx.background_executor().timer(Duration::from_millis(300)).await;
    check("approving a fork leaves the project's own request as it was", parent_request(cx) == before);
    let _ = window.update(cx, |shell, _, cx| {
        shell.close_approval(cx);
        shell.scope = Default::default();
    });

    // A box.ssh server's host keys are read after Approve and trusted in the panel, never a console.
    let asked = window
        .update(cx, |shell, _, cx| {
            shell.open_approval("orbit-web", cx);
            let doc = shell.shared().world.lock().ok().map(|w| demo::ssh_approval_json(&w, "orbit-web"));
            shell.approve = Some(approve::Session::simulated_with_keys("orbit-web", doc, Some(demo::ssh_host_keys_json("orbit-web"))));
            let consoles = shell.consoles.len();
            shell.answer_approval(true, cx);
            let review = shell.approve.as_ref().map(|s| s.review()).unwrap_or_default();
            let keys = review.parts.iter().any(|p| p.title == "SSH host keys" && p.rows.iter().any(|r| r.text.contains("SHA256:3vKc")));
            (review.question, keys, review.done, shell.consoles.len() == consoles)
        })
        .ok();
    check(
        "a box.ssh server's host keys are asked about in the panel after the yes",
        asked.as_ref().is_some_and(|(question, keys, done, no_console)| {
            question.as_deref() == Some("Trust these host keys?") && *keys && done.is_none() && *no_console
        }),
    );
    let _ = window.update(cx, |shell, _, cx| shell.answer_approval(true, cx));
    let settled = window.update(cx, |shell, _, _| shell.approve.as_ref().and_then(|s| s.done())).ok().flatten();
    check("trusting them in the panel saves the review", settled == Some(true));
    let _ = window.update(cx, |shell, _, cx| {
        shell.close_approval(cx);
        shell.scope = Default::default();
    });

    // The label field of an open task: a comma ends a label, and another task starts empty.
    let labels_of = |cx: &mut gpui::AsyncApp, title: &'static str| {
        window
            .update(cx, |shell, _, _| {
                let world = shell.shared().world.lock().unwrap_or_else(|e| e.into_inner());
                world
                    .projects
                    .iter()
                    .flat_map(|p| p.tasks.iter())
                    .find(|t| t.title.contains(title))
                    .map(|t| t.more.labels.clone())
                    .unwrap_or_default()
            })
            .unwrap_or_default()
    };
    let _ = window.update(cx, |shell, _, cx| {
        shell.open_task_titled("Store API keys hashed", cx);
        shell.label_input.update(cx, |i, cx| i.set_text("Needs Design,", cx));
    });
    cx.background_executor().timer(Duration::from_millis(200)).await;
    check(
        "a comma in the label field adds the label, in the form a header holds",
        labels_of(cx, "Store API keys hashed").contains(&"needs-design".to_string()),
    );
    let held = |cx: &mut gpui::AsyncApp, words: &str| {
        window.update(cx, |shell, _, cx| shell.doc_reader_texts(cx).iter().any(|text| text.contains(words))).unwrap_or(false)
    };
    // An invisible window draws only when asked, and a frame is what makes the fields.
    let draw = |cx: &mut gpui::AsyncApp| {
        let _ = cx.update_window(window.into(), |_, window, cx| window.draw(cx).clear(cx));
    };
    draw(cx);
    check("an open decision's text is held by fields it can be selected and copied from", held(cx, "A hashed key cannot be shown again"));
    let _ = window.update(cx, |shell, _, cx| {
        shell.label_input.update(cx, |i, cx| i.set_text("half", cx));
        shell.open_task_titled("Lock a closed", cx);
    });
    let left = window.update(cx, |shell, _, cx| shell.label_input.read(cx).text()).unwrap_or_default();
    check("opening another task empties the label field", left.is_empty());
    cx.background_executor().timer(Duration::from_millis(200)).await;
    draw(cx);
    check(
        "a task's description is held by such fields, and the task shown before has none left",
        held(cx, "does not do this today") && !held(cx, "A hashed key cannot be shown again"),
    );
    let _ = window.update(cx, |shell, _, cx| {
        shell.put_label("billing".into(), cx);
        shell.remove_label("billing", cx);
        shell.close_task(cx);
    });
    let kept = window.update(cx, |shell, _, cx| shell.doc_reader_texts(cx).len()).unwrap_or(1);
    check("closing the task drops the fields that held its text", kept == 0);
    check("a label taken off a task is gone", !labels_of(cx, "Lock a closed").contains(&"billing".to_string()));
    key(cx, "cmd-1");
    click(cx, 100.0, 424.0);
    check("a click on a project narrows to it", scope(cx).project.as_deref() == Some("atlas-api") && scope(cx).run.is_none());
    click(cx, 120.0, 452.0);
    check("a click on an agent under it narrows to that agent", scope(cx).run.as_deref() == Some("a41c"));
    click(cx, 100.0, 392.0);
    check("All projects clears the scope", scope(cx).is_all());
    click(cx, 100.0, 179.0);
    check("a click on Tasks in the rail opens the Tasks page", state(cx).0 == Page::Tasks);
    snap(cx, "task-card");
    click(cx, 400.0, 226.0);
    check("a click on a task card opens its detail", state(cx).1);
    click(cx, 1404.0, 45.0);
    check("the close button closes the detail", !state(cx).1);
    click(cx, 100.0, 247.0);
    check("a click on Network opens the Network page", state(cx).0 == Page::Network);
    let activity =
        |cx: &mut gpui::AsyncApp| window.update(cx, |s, _, _| s.showing_activity().then_some(s.activity.view.hosts)).ok().flatten();
    click(cx, 950., 110.);
    check("blocked count opens the activity page", activity(cx) == Some(false));
    key(cx, "cmd-[");
    check("Back restores the network map", activity(cx).is_none() && state(cx).0 == Page::Network);
    key(cx, "cmd-]");
    check("Forward returns to blocked activity", activity(cx) == Some(false));
    click(cx, 1230., 88.);
    for c in "codx".chars() {
        let _ = cx.update_window(any, |_, window, cx| {
            window.dispatch_keystroke(Keystroke { modifiers: Modifiers::default(), key: c.to_string(), key_char: Some(c.to_string()) }, cx);
        });
    }
    key(cx, "left");
    key(cx, "backspace");
    let query = |cx: &mut gpui::AsyncApp| window.update(cx, |s, _, cx| s.activity.query(cx)).unwrap_or_default();
    let edited = query(cx) == "cox";
    key(cx, "escape");
    check("editing activity search and clearing it keeps the page open", edited && query(cx).is_empty() && activity(cx).is_some());
    click(cx, 373., 35.);
    click(cx, 1280., 110.);
    check("Hosts blocked opens the host ranking", activity(cx) == Some(true));
    click(cx, 550., 330.);
    key(cx, "escape");
    check("host drill-down opens Attempts and Escape clears its filter", activity(cx) == Some(false));
    key(cx, "escape");
    check("Escape returns to the map", activity(cx).is_none() && state(cx).0 == Page::Network);
    let _ = window.update(cx, |s, _, cx| s.open_record("atlas-api", "c2d8", cx));
    send(cx, vec![]);
    click(cx, 1205., 110.);
    let pinned = activity(cx) == Some(false);
    snap(cx, "one-run");
    key(cx, "cmd-[");
    check(
        "a run's blocked count opens its attempts and Back restores the same record",
        pinned && activity(cx).is_none() && window.update(cx, |s, _, _| s.record.as_ref().is_some_and(|r| r.1 == "c2d8")).unwrap_or(false),
    );
    key(cx, "escape");
    key(cx, "cmd-6");
    check("cmd-6 opens Boxes", state(cx).0 == Page::Boxes);
    // Boxes: coop's helpers are folded, a click opens a log, and a project's
    // services stop and start.
    let boxes = |cx: &mut gpui::AsyncApp| {
        window
            .update(cx, |shell, _, _| {
                let w = shell.shared().world.lock().unwrap_or_else(|e| e.into_inner());
                (
                    w.boxes.iter().filter(|b| b.internal).count(),
                    w.boxes.iter().filter(|b| b.group == "atlas-api" && b.is_service()).count(),
                    shell.show_helpers,
                    shell.tail.as_ref().map(|t| t.lines.lock().map(|l| l.len()).unwrap_or(0)),
                    w.boxes.len(),
                )
            })
            .unwrap_or((0, 0, true, None, 0))
    };
    check("coop's own helper containers start folded away", boxes(cx).0 > 0 && !boxes(cx).2);
    let before_stop = boxes(cx).4;
    // The project header and first container sit below the diagnostics strip and cards.
    let services_y = 302.0;
    let container_y = 350.0;
    click(cx, 1383.0, container_y);
    let armed = window.update(cx, |shell, _, _| shell.delete_armed.is_some()).unwrap_or(false);
    key(cx, "tab");
    key(cx, "escape");
    key(cx, "enter");
    check(
        "Escape cancels a focused Stop choice even if Return follows",
        armed && boxes(cx).4 == before_stop && window.update(cx, |shell, _, _| shell.delete_armed.is_none()).unwrap_or(false),
    );
    click(cx, 500.0, container_y);
    snap(cx, "boxes-log");
    check("a click on a container opens the end of its log", boxes(cx).3.is_some_and(|lines| lines > 0));
    send(
        cx,
        vec![PlatformInput::Scroll(gpui::ScrollEvent {
            position: point(px(620.), px(705.)),
            delta: gpui::ScrollDelta::Pixels(point(px(0.), px(200.))),
            modifiers: Modifiers::default(),
            touch_phase: gpui::TouchPhase::Moved,
            source: Default::default(),
        })],
    );
    let position = point(px(360.), px(705.));
    let modifiers = Modifiers::default();
    send(
        cx,
        vec![
            PlatformInput::MouseDown(MouseDownEvent { button: MouseButton::Left, position, modifiers, click_count: 3, first_mouse: false }),
            PlatformInput::MouseUp(MouseUpEvent { button: MouseButton::Left, position, modifiers, click_count: 3 }),
        ],
    );
    let selected = |cx: &mut gpui::AsyncApp| {
        window
            .update(cx, |s, _, cx| s.output_fields.borrow().get("container-log").map(|f| f.read(cx).selected()))
            .ok()
            .flatten()
            .unwrap_or_default()
    };
    let line = selected(cx);
    let _ = window.update(cx, |s, _, cx| {
        if let Some(tail) = &s.tail {
            tail.lines.lock().unwrap().extend(["one".into(), "two".into(), "three".into()]);
        }
        cx.notify();
    });
    send(cx, vec![]);
    snap(cx, "log-paused");
    let unread = |cx: &mut gpui::AsyncApp| {
        window.update(cx, |s, _, _| s.scroll("container-log").paused_count(s.tail.as_ref()?.lines.lock().ok()?.len())).ok().flatten()
    };
    let paused = unread(cx);
    check("new log output preserves the selected line", !line.is_empty() && selected(cx) == line);
    // The newest-line arrow at the log's bottom right.
    click(cx, 1400., 836.);
    check(
        "a scrolled log counts incoming lines until its newest-line arrow",
        paused == Some(3) && unread(cx).is_none() && selected(cx).is_empty(),
    );
    // A page up from the newest line, then a page down, move the log by its height.
    let log_y = |cx: &mut gpui::AsyncApp| window.update(cx, |s, _, _| f32::from(s.scroll("container-log").handle.offset().y)).unwrap_or(0.);
    let bottom = log_y(cx);
    click(cx, 1342., 836.);
    send(cx, vec![]);
    let up = log_y(cx);
    click(cx, 1371., 836.);
    send(cx, vec![]);
    let down = log_y(cx);
    check("the log's page-up and page-down arrows move it by a page", up > bottom + 50. && down < up - 50.);
    let _ = window.update(cx, |shell, _, cx| {
        shell.close_log();
        cx.notify();
    });
    click(cx, 1341.0, services_y);
    check(
        "Stop services stops a project's services",
        boxes(cx).1 == 0
            && window.update(cx, |shell, _, _| shell.toast.as_ref().is_some_and(|t| t.text.contains("Stopped"))).unwrap_or(false),
    );
    let _ = window.update(cx, |shell, _, cx| shell.services("atlas-api", "", ui::ServiceAction::Start, cx));
    send(cx, vec![]);
    let transcript = |cx: &mut gpui::AsyncApp| {
        window
            .update(cx, |shell, _, _| {
                shell.console.as_ref().map(|c| {
                    let text = c.text.lock().unwrap();
                    (text.partial.clone(), text.lines.join("\n"))
                })
            })
            .ok()
            .flatten()
            .unwrap_or_default()
    };
    let first = transcript(cx);
    check(
        "Start services shows the volume and its question in the bottom terminal",
        first.0.contains(start::VOLUMES_QUESTION) && first.1.contains("atlas-api-shared-pgdata") && boxes(cx).1 == 0,
    );
    let _ = window.update(cx, |shell, _, cx| shell.answer_demo_services(true, cx));
    let second = transcript(cx);
    let _ = window.update(cx, |shell, _, cx| shell.answer_demo_services(false, cx));
    send(cx, vec![]);
    check(
        "answering the volume and secret-file questions in the terminal starts the services",
        second.0.contains(start::FILES_QUESTION) && boxes(cx).1 > 0 && transcript(cx).1.contains("Services ready"),
    );
    let _ = window.update(cx, |shell, _, cx| shell.close_consoles(cx));
    key(cx, "cmd-4");
    let review = window
        .update(cx, |shell, _, _| {
            (shell.page, shell.landing.clone(), shell.review.as_ref().map(|r| (r.commits.len(), r.diff.rows.len())).unwrap_or((0, 0)))
        })
        .unwrap_or((Page::Overview, None, (0, 0)));
    check(
        "cmd-4 opens Review on the fork that is ready to merge",
        review.0 == Page::Review
            && review.1 == Some(ui::Landing::Fork { project: "atlas-api".into(), name: "quota".into() })
            && review.2.0 > 0
            && review.2.1 > 5,
    );

    click(cx, 783., 166.);
    click(cx, 880., 219.);
    cx.background_executor().timer(Duration::from_millis(180)).await;
    let selected = window.update(cx, |s, _, cx| {
        let selected = s.tab == ui::Tab::Commits && s.fork_commit.is_some();
        if selected {
            s.go_back(cx);
        }
        selected && s.landing == review.1 && s.fork_commit.is_none() && s.tab == ui::Tab::Commits
    }).unwrap_or(false);
    check("a fork commit opens inside the fork and Back restores its list", selected);

    let _ = window.update(cx, |s, _, cx| {
        s.tab = ui::Tab::Files;
        cx.notify();
    });
    send(cx, vec![]);
    let scroll_diff = |cx: &mut gpui::AsyncApp, y, delta| {
        send(
            cx,
            vec![PlatformInput::Scroll(gpui::ScrollEvent {
                position: point(px(900.), px(y)),
                delta: gpui::ScrollDelta::Pixels(point(px(0.), px(delta))),
                modifiers: Modifiers::default(),
                touch_phase: gpui::TouchPhase::Moved,
                source: Default::default(),
            })],
        );
        send(cx, vec![]);
        window.update(cx, |s, _, _| s.diff_rows.logical_scroll_top().item_ix).unwrap_or_default()
    };
    let first = scroll_diff(cx, 420., -150.);
    let second = scroll_diff(cx, 256., -48.);
    snap(cx, "pinned");
    check("wheel over a pinned file header keeps scrolling the code", first > 0 && second > first);
    click(cx, 1368., 256.);
    send(cx, vec![]);
    check(
        "Viewed on a pinned header folds only that file without opening a comment underneath",
        window
            .update(cx, |s, _, _| s.composing.is_none() && s.open_files().first().is_some_and(|f| s.is_viewed(f) && s.is_folded(f)))
            .unwrap_or(false),
    );
    click(cx, 1368., 256.);
    scroll_diff(cx, 420., 600.);
    key(cx, "cmd-\\");
    key(cx, "cmd-shift-u");
    send(cx, vec![]);
    snap(cx, "wide-next");
    let advanced = window
        .update(cx, |s, _, _| {
            let files = s.open_files();
            s.wide_diff
                && files.get(1).is_some_and(|file| s.diff_anchor.get() == Some(file.row))
                && !files.iter().any(|file| s.is_viewed(file))
        })
        .unwrap_or(false);
    key(cx, "cmd-\\");
    check(
        "widening and stepping to the next file leaves viewed marks alone",
        advanced && window.update(cx, |s, _, _| !s.wide_diff).unwrap_or(false),
    );

    // Land a fork: run its checks, merge it with the two-press confirm, then
    // sign what another project's loop left unsigned.
    let wait_op = async |cx: &mut gpui::AsyncApp| {
        for _ in 0..120 {
            cx.background_executor().timer(Duration::from_millis(150)).await;
            if !window.update(cx, |shell, _, _| shell.op_running()).unwrap_or(false) {
                break;
            }
        }
        cx.background_executor().timer(Duration::from_millis(400)).await;
        window.update(cx, |shell, _, _| shell.op.as_ref().and_then(|op| op.state.lock().ok().and_then(|s| s.exit))).ok().flatten()
    };
    // Run checks is on the Checks tab, on the row of the first project check.
    let _ = window.update(cx, |shell, _, cx| {
        shell.tab = ui::Tab::Checks;
        cx.notify();
    });
    send(cx, Vec::new());
    click(cx, 1357.0, 310.0);
    check(
        "Run checks starts the fork's checks and opens the Checks tab",
        window
            .update(cx, |shell, _, _| shell.tab == ui::Tab::Checks && shell.op.as_ref().is_some_and(|op| op.kind == model::OpKind::Checks))
            .unwrap_or(false),
    );
    check("the checks finish and pass", wait_op(cx).await == Some(0));
    snap(cx, "checks-passed");
    let steps = window
        .update(cx, |shell, _, _| {
            shell.check_run("atlas-api", "quota").map(|op| op.state.lock().map(|s| model::read_checks(&s.lines, s.exit)).ok())
        })
        .ok()
        .flatten()
        .flatten();
    check(
        "the Checks tab reads the rebase and each named check out of coop's output",
        steps.is_some_and(|r| {
            r.rebase == model::StepState::Passed
                && r.gate == model::StepState::Passed
                && r.checks
                    .iter()
                    .map(|c| (c.name.as_str(), c.command.as_str(), c.state))
                    .eq([("lint", "make lint", model::StepState::Passed), ("test", "make test", model::StepState::Passed)])
                && !r.gate_lines.is_empty()
        }),
    );
    let ahead = |cx: &mut gpui::AsyncApp, project: &'static str| {
        window
            .update(cx, |shell, _, _| {
                shell
                    .shared()
                    .world
                    .lock()
                    .ok()
                    .and_then(|w| w.project(project).and_then(|p| p.branch.as_ref().map(|b| (b.ahead.len(), b.unsigned()))))
            })
            .ok()
            .flatten()
            .unwrap_or((0, 0))
    };
    let before_merge = ahead(cx, "atlas-api").0;
    click(cx, 1390.0, 90.0);
    check("Merge asks before it merges", window.update(cx, |shell, _, _| shell.confirm_merge && !shell.op_running()).unwrap_or(false));
    snap(cx, "merge-confirm");
    click(cx, 1316.0, 198.0);
    let merged = wait_op(cx).await == Some(0);
    let after = window
        .update(cx, |shell, _, _| {
            (
                shell.landing.clone(),
                shell
                    .shared()
                    .world
                    .lock()
                    .map(|w| w.project("atlas-api").is_some_and(|p| p.forks.iter().any(|f| f.name == "quota")))
                    .unwrap_or(true),
            )
        })
        .unwrap_or((None, true));
    check(
        "the merge lands the fork's commits on the branch and removes the fork",
        merged && !after.1 && ahead(cx, "atlas-api").0 > before_merge,
    );
    check(
        "after a merge the window moves to the branch, the next step",
        after.0 == Some(ui::Landing::Branch { project: "atlas-api".into() }),
    );
    // Discard a fork: the first press only asks, the second deletes it.
    let has_fork = |cx: &mut gpui::AsyncApp| {
        window
            .update(cx, |shell, _, _| {
                shell
                    .shared()
                    .world
                    .lock()
                    .map(|w| w.project("dispatch").is_some_and(|p| p.forks.iter().any(|f| f.name == "leases")))
                    .unwrap_or(false)
            })
            .unwrap_or(false)
    };
    let _ = window.update(cx, |shell, _, cx| shell.open_fork("dispatch", "leases", cx));
    send(cx, Vec::new());
    let _ = window.update(cx, |shell, _, cx| {
        shell.confirm_discard = true;
        cx.notify();
    });
    send(cx, Vec::new());
    snap(cx, "discard-confirm");
    check("Discard asks before it deletes the fork", has_fork(cx));
    let _ = window.update(cx, |shell, _, cx| shell.open_fork("dispatch", "leases", cx));
    check("opening a fork again drops the question", window.update(cx, |shell, _, _| !shell.confirm_discard).unwrap_or(false));
    let _ = window.update(cx, |shell, _, cx| {
        shell.discard_fork("dispatch", "leases", cx);
    });
    check("a stale confirm click cannot discard a reopened fork", has_fork(cx));
    let _ = window.update(cx, |shell, _, cx| {
        shell.confirm_discard = true;
        shell.discard_fork("dispatch", "leases", cx);
    });
    send(cx, Vec::new());
    check(
        "the second press deletes the fork and leaves its page",
        !has_fork(cx) && window.update(cx, |shell, _, _| shell.landing.is_none()).unwrap_or(false),
    );
    let _ = window.update(cx, |shell, _, cx| shell.open_branch("dispatch", cx));
    send(cx, Vec::new());
    snap(cx, "branch");
    {
        let sha = window
            .update(cx, |shell, _, _| {
                shell.shared().world.lock().ok().and_then(|w| {
                    w.project("dispatch").and_then(|p| p.branch.as_ref().and_then(|b| b.ahead.first().map(|c| c.sha.clone())))
                })
            })
            .ok()
            .flatten()
            .unwrap_or_default();
        let _ = window.update(cx, |shell, _, cx| shell.open_commit("dispatch", &sha, cx));
        send(cx, Vec::new());
        check(
            "a commit opened from a branch remembers the way back",
            !sha.is_empty() && window.update(cx, |shell, _, _| shell.commit_from.as_deref() == Some("dispatch")).unwrap_or(false),
        );
        let _ = window.update(cx, |shell, _, cx| shell.open_branch("dispatch", cx));
        send(cx, Vec::new());
    }
    let unsigned_before = ahead(cx, "dispatch").1;
    click(cx, 1369.0, 93.0);
    let quiet =
        |cx: &mut gpui::AsyncApp| window.update(cx, |shell, _, _| shell.consoles.iter().all(|c| c.title != "coop sign")).unwrap_or(false);
    let quiet_start = quiet(cx);
    let signed = wait_op(cx).await == Some(0);
    check("Sign signs the branch's unsigned commits", unsigned_before > 0 && signed && ahead(cx, "dispatch").1 == 0);
    check("successful signing leaves the terminal closed throughout", quiet_start && quiet(cx));

    // Push one branch, then every branch that is left. The button pushes at once.
    let _ = window.update(cx, |shell, _, cx| {
        shell.open_branch("ledger", cx);
        shell.ask_push(vec!["ledger".to_string()], false, cx);
    });
    let pushed = wait_op(cx).await == Some(0);
    check("Push pushes the branch at once, and nothing waits on it after", pushed && ahead(cx, "ledger").0 == 0);
    cx.background_executor().timer(Duration::from_millis(300)).await;
    send(cx, Vec::new());
    snap(cx, "pushed");
    let quiet_push = |cx: &mut gpui::AsyncApp| {
        window.update(cx, |shell, _, _| shell.consoles.iter().all(|c| !c.label.starts_with("Push ·"))).unwrap_or(false)
    };
    check("successful pushes leave the terminal closed", quiet_push(cx));
    let failed_log = window.update(cx, |shell, _, cx| {
        let Some(op) = shell.op.clone() else { return false };
        op.say("Remote rejected the push");
        op.end(1);
        shell.op_console(&op, cx);
        shell.op_console(&op, cx);
        shell.consoles.iter().filter(|c| c.label == "Push · ledger").count() == 1 && shell.console.as_ref().is_some_and(|c| {
            let text = c.text.lock().unwrap_or_else(|e| e.into_inner());
            c.label == "Push · ledger" && text.exit == Some(1) && text.lines.iter().any(|l| l.contains("Remote rejected"))
        })
    }).unwrap_or(false);
    check("a failed push opens its final output once", failed_log);
    let _ = window.update(cx, |shell, _, cx| shell.close_consoles(cx));
    let _ = window.update(cx, |shell, _, cx| shell.ask_push(vec!["atlas-api".to_string(), "dispatch".to_string()], true, cx));
    let quiet_start = quiet_push(cx);
    let pushed_all = wait_op(cx).await == Some(0);
    check("Push all stays quiet while running and on success", quiet_start && quiet_push(cx));
    check("Push all pushes every branch that is left", pushed_all && ahead(cx, "atlas-api").0 == 0 && ahead(cx, "dispatch").0 == 0);
    let _ = window.update(cx, |shell, _, cx| shell.close_consoles(cx));
    send(cx, Vec::new());

    // Answer a decision: open the blocked task, type, press enter.
    let blocked = |cx: &mut gpui::AsyncApp| {
        window
            .update(cx, |shell, _, _| shell.shared().world.lock().map(|w| w.needs.iter().filter(|n| n.task.is_some()).count()).unwrap_or(0))
            .unwrap_or(0)
    };
    let before_answer = blocked(cx);
    let _ = window.update(cx, |shell, _, cx| shell.open_first_blocked(cx));
    send(cx, Vec::new());
    let _ = window.update(cx, |shell, _, cx| shell.answer_input.update(cx, |i, cx| i.set_text("B", cx)));
    send(cx, Vec::new());
    let field = window.update(cx, |shell, _, cx| shell.answer_input.read(cx).text()).unwrap_or_default();
    check("typing lands in the answer field", field == "B");
    // The card offers the question's options and its recommendation. A press fills the field
    // with the whole text and sends nothing.
    let offered = window.update(cx, |shell, _, _| shell.open_choices()).unwrap_or_default();
    check(
        "a blocked task with one question offers its options, and marks the one its recommendation names",
        offered.options.len() == 3 && offered.recommended == "A" && !offered.recommendation.is_empty(),
    );
    let _ = window.update(cx, |shell, window, cx| {
        // An option nobody lettered, as most decisions written before coop lettered them have.
        let open = shell.task.clone();
        shell.shared().update(|w| {
            let project = open.as_ref().and_then(|(p, _)| w.projects.iter_mut().find(|x| x.name == *p));
            let task = project.and_then(|p| p.tasks.iter_mut().find(|t| open.as_ref().is_some_and(|(_, id)| t.id == *id)));
            if let Some(d) = task.and_then(|t| t.more.decision.as_mut()) {
                let d = std::sync::Arc::make_mut(d);
                d.options = vec!["Yes, drop the button: a lost key is replaced.".into(), "No: keep encrypting.".into()];
                (d.recommendation, d.recommended) = ("Drop it. It is the smallest change.".into(), String::new());
            }
        });
        let offered = shell.open_choices();
        shell.use_as_answer(&offered.recommendation, window, cx);
    });
    let field = window.update(cx, |shell, _, cx| shell.answer_input.read(cx).text()).unwrap_or_default();
    check("Use recommendation puts the whole recommendation in the answer field", field == "Drop it. It is the smallest change.");
    check("filling the field sends nothing", blocked(cx) == before_answer);
    let _ = window.update(cx, |shell, window, cx| {
        let offered = shell.open_choices();
        shell.use_as_answer(&offered.options[0], window, cx);
    });
    send(cx, Vec::new());
    let field = window.update(cx, |shell, _, cx| shell.answer_input.read(cx).text()).unwrap_or_default();
    check(
        "pressing an option that has no letter puts its whole text in the answer field",
        field == "Yes, drop the button: a lost key is replaced.",
    );
    send(
        cx,
        vec![PlatformInput::KeyDown(KeyDownEvent {
            keystroke: Keystroke { modifiers: Modifiers::default(), key: "enter".into(), key_char: None },
            is_held: false,
            prefer_character_input: false,
        })],
    );
    check("enter sends the answer and the decision leaves the list", blocked(cx) + 1 == before_answer);
    // The next task that waits for an answer opens at once, so answers can follow one another.
    let open_now = |cx: &mut gpui::AsyncApp| window.update(cx, |shell, _, _| shell.task.clone()).ok().flatten();
    let next = open_now(cx);
    let waits = |cx: &mut gpui::AsyncApp, id: &str| {
        let id = id.to_string();
        window
            .update(cx, |shell, _, _| {
                shell.shared().world.lock().map(|w| w.needs.iter().any(|n| n.task.as_deref() == Some(id.as_str()))).unwrap_or(false)
            })
            .unwrap_or(false)
    };
    check("after an answer the next blocked task is open", next.as_ref().is_some_and(|(_, id)| waits(cx, id)));
    let _ = window.update(cx, |shell, _, cx| {
        shell.answer_input.update(cx, |i, cx| i.set_text("A", cx));
        shell.send_answer(cx);
    });
    check("after the last answer the panel closes", blocked(cx) + 2 == before_answer && (open_now(cx).is_none() || blocked(cx) > 0));
    key(cx, "cmd-1");
    check("cmd-1 opens Overview", state(cx).0 == Page::Overview);

    // Point at a blocked attempt on the throughput chart. The chart scrolls with the clock, its
    // 90 s across the chart's width, and a mark counts as pointed at within 7 px: under load a
    // point worked out before one draw is off the mark by the next, so the pointer follows it.
    let at = point_until(window, cx, "a blocked attempt on the throughput chart under the pointer", blocked_mark, |shell| {
        shell.hovered_blocks.get() > 0
    })
    .await;
    let pointed = window.update(cx, |shell, _, _| shell.hovered_blocks.get() > 0).unwrap_or(false);
    snap(cx, "chart-hover");
    check("pointing at a blocked attempt on the chart shows what was blocked", pointed);
    if !pointed {
        println!("      at {at:?}");
    }

    // The blocked-host item's button opens why it was blocked, and the rule, beside the Network page.
    let before = cx.update(|cx| cx.read_from_clipboard());
    let row = window
        .update(cx, |shell, _, _| {
            shell.shared().world.lock().ok().and_then(|w| w.needs.iter().position(|n| n.kind == model::NeedKind::Blocked))
        })
        .ok()
        .flatten()
        .unwrap_or(0);
    snap(cx, "needs");
    click(cx, 790.0, 292.0 + 62.0 * row as f32);
    let opened = window
        .update(cx, |shell, _, _| {
            let said = shell.blocked_info.as_ref().is_some_and(|(_, _, b)| b.fix.is_some() && !b.how.is_empty());
            (shell.page, shell.blocked.clone(), said && shell.blocked_fork.is_none())
        })
        .ok();
    check(
        "the blocked-host button opens the host and its rule beside the Network page",
        opened
            .is_some_and(|(page, open, fix)| page == Page::Network && open.is_some_and(|(_, host)| host == "registry.yarnpkg.com") && fix),
    );
    let _ = window.update(cx, |shell, _, cx| shell.close_blocked(cx));

    // Comment on a line of a commit that landed, and send it as a task.
    let comments = |cx: &mut gpui::AsyncApp| {
        window.update(cx, |shell, _, _| (shell.composing.is_some(), shell.open_comments().to_vec())).unwrap_or((false, Vec::new()))
    };
    let enter = || {
        PlatformInput::KeyDown(KeyDownEvent {
            keystroke: Keystroke { modifiers: Modifiers::default(), key: "enter".into(), key_char: None },
            is_held: false,
            prefer_character_input: false,
        })
    };
    let _ = window.update(cx, |shell, _, cx| {
        let sha = shell
            .shared()
            .world
            .lock()
            .ok()
            .and_then(|w| w.shipped.iter().find(|c| c.project == "ledger").map(|c| c.sha.clone()))
            .unwrap_or_default();
        shell.open_commit("ledger", &sha, cx);
    });
    send(cx, Vec::new());
    click(cx, 910.0, 278.0);
    check("a click on a line of a diff opens the comment field under it", comments(cx).0);
    let _ = window.update(cx, |shell, _, cx| shell.comment_input.update(cx, |input, cx| input.set_text("Cover the empty case too", cx)));
    send(cx, Vec::new());
    snap(cx, "comment-typed");
    let retained = window.update(cx, |s, _, cx| {
        let files = s.open_files();
        let Some(file) = files.first() else { return false };
        s.toggle_viewed(&file.path, cx);
        !s.is_folded(file) && !s.is_viewed(file) && s.composing.is_some() && s.comment_input.read(cx).text() == "Cover the empty case too"
    });
    check("a sticky header cannot hide an unfinished comment", retained.unwrap_or(false));
    send(cx, vec![enter()]);
    let kept = comments(cx);
    check(
        "enter keeps the comment on its line and sends nothing",
        !kept.0 && kept.1.len() == 1 && kept.1[0].text == "Cover the empty case too" && kept.1[0].sent.is_none() && kept.1[0].line > 0,
    );
    snap(cx, "comment-kept");
    // The commit closed a task, so its comments would reopen that task. This check is of the
    // other choice: a new task.
    let reopens = window.update(cx, |shell, _, _| {
        let world = shell.shared().clone();
        let world = world.world.lock().unwrap_or_else(|e| e.into_inner());
        matches!(shell.review_draft(&world, ""), Some(ui::ReviewDraft::Task { ref argv, .. }) if argv.get(2).is_some_and(|v| v == "reopen") && argv.get(4).is_some_and(|f| f.contains("Cover the empty case too")))
    }).unwrap_or(false);
    check("comments on a commit that closed a task would reopen that task with them", reopens);
    let _ = window.update(cx, |shell, _, cx| { shell.review_as_new = true; shell.send_review(cx) });
    send(cx, Vec::new());
    let sent = comments(cx).1.first().and_then(|c| c.sent.clone()).unwrap_or_default();
    let task = window
        .update(cx, |shell, _, _| {
            shell.shared().world.lock().ok().and_then(|w| {
                w.project("ledger").and_then(|p| {
                    p.tasks
                        .iter()
                        .find(|t| t.id == sent)
                        .map(|t| (t.state == model::TaskState::Todo, t.docs.as_ref().map(|d| d.task.clone()).unwrap_or_default()))
                })
            })
        })
        .ok()
        .flatten();
    check(
        "Send as a task adds one task that carries the comment, its line and the commit",
        task.as_ref().is_some_and(|(todo, text)| {
            *todo && text.contains("Cover the empty case too") && text.contains("git show") && text.contains(&kept.1[0].place())
        }),
    );
    snap(cx, "comment-sent");
    let linked = window
        .update(cx, |shell, _, _| {
            let alert = matches!(&shell.toast, Some(ui::Toast { open: Some(ui::Made::Task { project, id }), .. }) if project == "ledger" && *id == sent);
            alert && shell.filed_task("ledger", &sent) == Some(model::TaskState::Todo)
        })
        .unwrap_or(false);
    check("the alert and the comment both lead to the task the comment was filed as", linked);
    // The simulation moves on with the clock while the window runs: its loops take queued tasks,
    // and finish the ones others wait on. Under load a check gets there later, so one that reads
    // the world it changed holds the simulation still for the while. The simulation asks again
    // under the world's lock before each step, so none lands after the update that holds it.
    let hold = |cx: &mut gpui::AsyncApp, still: bool| {
        let _ = window.update(cx, |shell, _, _| {
            shell.shared().active.store(!still, std::sync::atomic::Ordering::Relaxed);
            shell.shared().update(|_| {});
        });
    };
    // The same on the next shipped commit, sent as it stands: the task it closed goes back to todo,
    // where the simulation's loop would take it at once.
    hold(cx, true);
    let closed = window.update(cx, |shell, _, cx| {
        let found = shell.shared().world.lock().ok().and_then(|w| w.shipped.iter().filter(|c| c.project == "ledger" && !c.task.is_empty()).nth(1).map(|c| (c.sha.clone(), c.task.clone())));
        if let Some((sha, _)) = &found {
            shell.open_commit("ledger", sha, cx);
        }
        found
    }).ok().flatten();
    send(cx, Vec::new());
    if let Some((_, task)) = closed {
        click(cx, 910.0, 278.0);
        let _ = window.update(cx, |shell, _, cx| shell.comment_input.update(cx, |input, cx| input.set_text("Name the constant", cx)));
        send(cx, Vec::new());
        send(cx, vec![enter()]);
        let _ = window.update(cx, |shell, _, cx| shell.send_review(cx));
        let reopened = |cx: &mut gpui::AsyncApp| {
            let todo = window.update(cx, |shell, _, _| {
                let world = shell.shared().world.lock().ok()?;
                world.project("ledger")?.find_task(&task).map(|t| t.state == model::TaskState::Todo)
            });
            todo.ok().flatten() == Some(true) && comments(cx).1.first().is_some_and(|c| c.sent.as_deref() == Some(task.as_str()))
        };
        let back = draw_until(any, cx, "the commit's task back in todo, with the comment sent to it", reopened).await;
        check("sending them reopens the task the commit closed", back);
    } else {
        check("sending them reopens the task the commit closed", false);
    }
    hold(cx, false);

    // Comment on a fork that is not merged, and ask its agent for changes.
    let _ = window.update(cx, |shell, _, cx| {
        shell.open_fork("ledger", "csv-export", cx);
        shell.tab = ui::Tab::Files;
        cx.notify();
    });
    send(cx, Vec::new());
    // A double click in the review note selects the word under it, as in every other field.
    let _ = window.update(cx, |shell, _, cx| {
        shell.review_note.update(cx, |input, cx| input.set_text("alpha beta gamma", cx));
        shell.run_menu = Some("review");
        cx.notify();
    });
    send(cx, Vec::new());
    {
        let (position, modifiers) = (point(px(930.), px(270.)), Modifiers::default());
        let press = |count| {
            vec![
                PlatformInput::MouseDown(MouseDownEvent {
                    button: MouseButton::Left,
                    position,
                    modifiers,
                    click_count: count,
                    first_mouse: false,
                }),
                PlatformInput::MouseUp(MouseUpEvent { button: MouseButton::Left, position, modifiers, click_count: count }),
            ]
        };
        send(cx, vec![PlatformInput::MouseMove(MouseMoveEvent { position, pressed_button: None, modifiers })]);
        send(cx, press(1));
        send(cx, press(2));
    }
    let word = window.update(cx, |shell, _, cx| shell.review_note.read(cx).selected()).unwrap_or_default();
    check("a double click in the review note selects the word", word == "beta");
    if word != "beta" {
        println!("      selected {word:?}");
    }
    // Up in the review note, inside its menu, moves the caret up a line and keeps the focus there.
    let note_caret = window
        .update(cx, |shell, window, cx| {
            shell.review_note.update(cx, |input, cx| input.set_text("one\ntwo\nthree", cx));
            window.focus(&gpui::Focusable::focus_handle(shell.review_note.read(cx), cx), cx);
            shell.review_note.read(cx).caret()
        })
        .unwrap_or(0);
    send(cx, Vec::new());
    key(cx, "up");
    let after = window
        .update(cx, |shell, window, cx| {
            let note = shell.review_note.read(cx);
            (shell.run_menu, gpui::Focusable::focus_handle(note, cx).is_focused(window), note.caret())
        })
        .ok();
    check(
        "Up in a menu's note field moves its caret, not the focus",
        after.is_some_and(|(menu, focused, caret)| menu == Some("review") && focused && caret < note_caret),
    );
    let _ = window.update(cx, |shell, _, cx| {
        shell.review_note.update(cx, |input, cx| input.set_text("", cx));
        shell.run_menu = None;
        cx.notify();
    });
    send(cx, Vec::new());
    click(cx, 910.0, 348.0);
    let _ = window.update(cx, |shell, _, cx| {
        shell.comment_input.update(cx, |input, cx| input.set_text("Stop after five attempts, not maxAttempts", cx))
    });
    send(cx, Vec::new());
    send(cx, vec![enter()]);
    snap(cx, "fork-comment");
    let on_fork = comments(cx).1;
    let _ = window.update(cx, |s, _, cx| {
        for file in s.open_files().iter() {
            s.toggle_viewed(&file.path, cx);
        }
    });
    send(cx, vec![]);
    key(cx, "cmd-shift-u");
    send(cx, vec![]);
    let found = window
        .update(cx, |s, _, cx| {
            let found = s.diff_anchor.get().is_some_and(|row| {
                s.open_comments().iter().any(|c| c.row == Some(row) && c.code.contains("maxAttempts") && c.sent.is_none())
            });
            for file in s.open_files().iter() {
                s.toggle_viewed(&file.path, cx);
            }
            found
        })
        .unwrap_or(false);
    check("after the last file the shortcut unfolds the unsent comment without sending it", found);
    let _ = window.update(cx, |shell, _, cx| shell.send_review(cx));
    send(cx, Vec::new());
    let fork = |cx: &mut gpui::AsyncApp| {
        window
            .update(cx, |shell, _, _| {
                (
                    shell
                        .shared()
                        .world
                        .lock()
                        .map(|w| w.project("ledger").is_some_and(|p| p.forks.iter().any(|f| f.name == "csv-export" && f.running)))
                        .unwrap_or(false),
                    shell.asked.get(&("ledger".to_string(), "csv-export".to_string())).copied(),
                )
            })
            .unwrap_or((false, None))
    };
    // The diff stays open after a review goes out: the answers come back under its lines.
    let on_activity = window.update(cx, |shell, _, _| shell.tab == ui::Tab::Files).unwrap_or(false);
    check(
        "Request changes hands the comment to the fork's agent",
        on_fork.len() == 1 && fork(cx).0 && fork(cx).1.is_some_and(|a| !a.answered) && on_activity,
    );
    // The agent's answer lands in the comment's thread, and a reply waits for the next send.
    send(cx, Vec::new());
    let thread = |cx: &mut gpui::AsyncApp| {
        window
            .update(cx, |shell, _, _| shell.open_comments().first().map(|c| (c.id, c.state(), c.replies.len(), c.unsent())))
            .ok()
            .flatten()
    };
    check(
        "the agent's answer to a review lands under the comment it answers",
        thread(cx) == Some((1, model::ThreadState::Fixed, 1, false)),
    );
    if thread(cx) != Some((1, model::ThreadState::Fixed, 1, false)) {
        println!("      thread is {:?}", thread(cx));
    }
    let _ = window.update(cx, |shell, window, cx| {
        shell.reply_to(0, window, cx);
        shell.comment_input.update(cx, |input, cx| input.set_text("Use the constant, not five", cx));
        shell.add_reply(cx);
    });
    send(cx, Vec::new());
    let drafted = window.update(cx, |shell, _, _| { let w = shell.shared().clone(); let w = w.world.lock().unwrap_or_else(|e| e.into_inner()); matches!(shell.review_draft(&w, ""), Some(ui::ReviewDraft::Message { ref text, .. }) if text.contains("#1") && text.contains("Use the constant")) }).unwrap_or(false);
    check(
        "a reply in a thread waits for the next send, by the comment's number",
        thread(cx) == Some((1, model::ThreadState::Replying, 2, true)) && drafted,
    );
    let _ = window.update(cx, |shell, _, cx| {
        shell.remove_reply(0, cx);
        shell.resolve_comment(0, cx);
    });
    send(cx, Vec::new());
    // Each place with agent pickers keeps its own picks, by kind and project.
    let kept = window
        .update(cx, |shell, _, cx| {
            shell.use_picks(0, "/tmp/a");
            shell.pick_run("model", Some("model-for-tasks".to_string()), cx);
            let other = shell.pick_of(1, "/tmp/a").1.1;
            let elsewhere = shell.pick_of(0, "/tmp/b").1.1;
            shell.use_picks(1, "/tmp/a");
            let in_use = shell.run_model.clone();
            shell.use_picks(0, "/tmp/a");
            let back = shell.run_model.clone();
            shell.pick_run("model", None, cx);
            (other, elsewhere, in_use, back)
        })
        .unwrap_or_default();
    // With only Codex signed in, a place nobody picked in shows and starts Codex, not the
    // built-in Claude. With no account read yet the built-in one stays.
    let started = window
        .update(cx, |shell, _, _| {
            shell.signed_in_for_check(&[]);
            let unread = shell.pick_of(2, "/tmp/c").0;
            shell.signed_in_for_check(&["codex"]);
            let shown = shell.pick_of(2, "/tmp/c").0;
            shell.use_picks(4, "/tmp/c");
            let starts = shell.run_spec();
            shell.use_picks(0, "/tmp/a");
            (unread, shown, starts)
        })
        .unwrap_or_default();
    // What starts may carry the model and effort last used with that agent, as "codex:model".
    let codex = |spec: &str| spec == "codex" || spec.starts_with("codex:");
    check(
        "with only one agent signed in, every place shows and starts that agent",
        started.0 == "claude" && started.1 == "codex" && codex(&started.2),
    );
    check(
        "a pick made in one place does not change another's, and comes back",
        kept.0.as_deref() != Some("model-for-tasks")
            && kept.1.as_deref() != Some("model-for-tasks")
            && kept.2.as_deref() != Some("model-for-tasks")
            && kept.3.as_deref() == Some("model-for-tasks"),
    );
    // A task that asks three things: one is picked out of order and answered, the task stays
    // blocked for the one still open, and the last answer sends it back to todo.
    let asks = window.update(cx, |shell, window, cx| {
        // An earlier check may have answered some of it: put it back to one answered of three.
        let mut found = None;
        shell.shared().update(|w| {
            if let Some(t) = w.projects.iter_mut().find(|p| p.name == "orbit-web").and_then(|p| p.tasks.iter_mut().find(|t| t.title.starts_with("Pick the date library"))) {
                let ask = |number: usize, question: &str, answered: bool| model::Question {
                    number,
                    question: question.into(),
                    why: "Because.".into(),
                    options: vec!["A. One".into(), "B. Two".into()],
                    answered,
                    answer: if answered { "A".into() } else { String::new() },
                    ..Default::default()
                };
                let all = vec![ask(1, "First?", true), ask(2, "Second?", false), ask(3, "Third?", false)];
                t.state = model::TaskState::Blocked;
                t.more.decision = Some(std::sync::Arc::new(model::OpenDecision {
                    number: Some(2),
                    question: "Second?".into(),
                    why: "Because.".into(),
                    total: 3,
                    answered: 1,
                    body: all[1].body(),
                    all,
                    ..Default::default()
                }));
                if let Some(docs) = t.docs.as_mut() {
                    docs.decision = "# Second?".into();
                }
                found = Some(t.id.clone());
            }
        });
        let Some(id) = found else { return None };
        shell.open_task("orbit-web", &id, cx);
        shell.pick_question(3, window, cx);
        shell.answer_input.update(cx, |i, cx| i.set_text("A", cx));
        shell.send_answer(cx);
        let state = |shell: &ui::Shell| shell.shared().world.lock().ok().and_then(|w| w.project("orbit-web").and_then(|p| p.find_task(&id).map(|t| (t.state, t.more.decision.as_ref().map(|d| (d.answered, d.all.iter().filter(|q| q.answered).map(|q| q.number).collect::<Vec<_>>(), d.number))))));
        let after_one = state(shell);
        shell.refresh_for_test(cx);
        shell.answer_input.update(cx, |i, cx| i.set_text("B", cx));
        shell.send_answer(cx);
        let after_all = state(shell).map(|s| s.0);
        shell.close_task(cx);
        Some((after_one, after_all))
    }).ok().flatten();
    check(
        "a task with several questions takes an answer to the picked one and goes to todo after the last",
        asks == Some((Some((model::TaskState::Blocked, Some((2, vec![1, 3], Some(2))))), Some(model::TaskState::Todo))),
    );
    if asks != Some((Some((model::TaskState::Blocked, Some((2, vec![1, 3], Some(2))))), Some(model::TaskState::Todo))) { println!("      {asks:?}"); }
    // The timeline: a queued task dropped on one above it goes just before it in the queue.
    let moved = window.update(cx, |shell, _, cx| {
        shell.task_group = model::TaskGroup::Timeline;
        let found = shell.shared().world.lock().ok().and_then(|w| {
            let p = w.project("atlas-api")?;
            let mut todo: Vec<&model::Task> = p.tasks.iter().filter(|t| t.state == model::TaskState::Todo && t.more.priority.is_empty()).collect();
            todo.sort_by(|a, b| a.queue_order().cmp(&b.queue_order()).then_with(|| a.id.cmp(&b.id)));
            Some((todo.first()?.id.clone(), todo.last()?.id.clone()))
        });
        let Some((first, last)) = found else { return None };
        views::timeline::drop_for_test(shell, "atlas-api", &last, &first, cx);
        let order = shell.shared().world.lock().ok().and_then(|w| {
            let p = w.project("atlas-api")?;
            let mut todo: Vec<&model::Task> = p.tasks.iter().filter(|t| t.state == model::TaskState::Todo && t.more.priority.is_empty()).collect();
            todo.sort_by(|a, b| a.queue_order().cmp(&b.queue_order()).then_with(|| a.id.cmp(&b.id)));
            Some((todo.first()?.id == last, todo.get(1)?.id == first))
        });
        // Put the ranks back as they were.
        shell.shared().update(|w| {
            if let Some(p) = w.projects.iter_mut().find(|p| p.name == "atlas-api") {
                for t in p.tasks.iter_mut() {
                    t.more.rank = 0;
                }
            }
        });
        shell.task_group = model::TaskGroup::State;
        order
    }).ok().flatten();
    check("a queued task dropped on the first one in the timeline goes first in the queue", moved == Some((true, true)));
    // The timeline: queued tasks that wait on nothing start together, and a dependent after its dependency.
    // The simulation finishes the tasks queued ones wait on as it runs, so the check holds it still
    // and makes its own chain of three queued tasks, put back after.
    let (was_page, was_scope) =
        window.update(cx, |shell, _, _| (shell.page, shell.scope.clone())).unwrap_or((Page::Tasks, Default::default()));
    hold(cx, true);
    let picked = window.update(cx, |shell, _, cx| {
        shell.page = Page::Tasks;
        shell.scope = Default::default();
        shell.task_group = model::TaskGroup::Timeline;
        (shell.timeline_scale, shell.timeline_pan) = (1.0, 0.0);
        let mut picked = None;
        shell.shared().update(|w| {
            let Some(p) = w.projects.iter_mut().find(|p| p.name == "atlas-api") else { return };
            let todo = |t: &&model::Task| t.state == model::TaskState::Todo && t.more.needs_host.is_none() && t.more.not_before.is_none();
            let ids: Vec<String> = p.tasks.iter().filter(todo).take(3).map(|t| t.id.clone()).collect();
            let [free, freed, after] = ids.as_slice() else { return };
            let mut was = Vec::new();
            for (id, on) in [(free, None), (freed, None), (after, Some(freed.clone()))] {
                if let Some(t) = p.tasks.iter_mut().find(|t| t.id == *id) {
                    was.push((id.clone(), std::mem::replace(&mut t.more.waits_on, on)));
                }
            }
            picked = Some((free.clone(), freed.clone(), after.clone(), was));
        });
        cx.notify();
        picked
    }).ok().flatten();
    let at = |cx: &mut gpui::AsyncApp, id: &str| {
        let key = ("atlas-api".to_string(), id.to_string());
        window.update(cx, |shell, _, _| shell.timeline_starts.borrow().get(&key).copied()).ok().flatten()
    };
    let ids = picked.clone().map(|(free, freed, after, _)| [free, freed, after]);
    draw_until(any, cx, "the three queued tasks' starts on the timeline", |cx| {
        ids.as_ref().is_some_and(|ids| ids.iter().all(|id| at(cx, id).is_some()))
    })
    .await;
    let starts = ids.as_ref().and_then(|[free, freed, after]| Some((at(cx, free)?, at(cx, freed)?, at(cx, after)?)));
    let _ = window.update(cx, |shell, _, cx| {
        shell.shared().update(|w| {
            let Some(p) = w.projects.iter_mut().find(|p| p.name == "atlas-api") else { return };
            for (id, on) in picked.iter().flat_map(|picked| picked.3.iter()) {
                if let Some(t) = p.tasks.iter_mut().find(|t| t.id == *id) {
                    t.more.waits_on = on.clone();
                }
            }
        });
        (shell.page, shell.scope, shell.task_group) = (was_page, was_scope.clone(), model::TaskGroup::State);
        cx.notify();
    });
    hold(cx, false);
    check(
        "queued tasks that wait on nothing start at the same place on the timeline",
        starts.is_some_and(|(free, freed, _)| free == freed),
    );
    check("a queued task that waits on another starts after that one's bar", starts.is_some_and(|(_, freed, after)| after > freed + 46.));
    if !starts.is_some_and(|(free, freed, after)| free == freed && after > freed + 46.) { println!("      {picked:?} {starts:?}"); }
    // Moving through time keeps the open task's row where it is on screen.
    let (page, scope) = window.update(cx, |shell, _, _| (shell.page, shell.scope.clone())).unwrap_or((Page::Tasks, Default::default()));
    let open = window.update(cx, |shell, _, cx| {
        shell.page = Page::Tasks;
        shell.scope = Default::default();
        shell.task_group = model::TaskGroup::Timeline;
        (shell.timeline_scale, shell.timeline_pan) = (1.0, 0.0);
        // The last project's queued task, below every other project's finished ones.
        let id = shell.shared().world.lock().ok().and_then(|w| w.projects.iter().rev().find_map(|p| p.tasks.iter().find(|t| t.state == model::TaskState::Todo).map(|t| (p.name.clone(), t.id.clone()))));
        if let Some((project, id)) = &id {
            shell.open_task(project, id, cx);
        }
        cx.notify();
        id
    }).ok().flatten();
    let row_at = |cx: &mut gpui::AsyncApp| window.update(cx, |shell, _, _| shell.timeline_anchor.take().map(|(k, at)| {
        let y = at as f32 * 36. + f32::from(shell.scroll("timeline").handle.offset().y);
        shell.timeline_anchor.replace(Some((k, at)));
        (at, y)
    })).ok().flatten();
    cx.background_executor().timer(Duration::from_millis(400)).await;
    send(cx, vec![]);
    // Scrolled down to the task, as a person looking at it is.
    let _ = window.update(cx, |shell, _, cx| {
        let anchor = shell.timeline_anchor.take();
        shell.timeline_anchor.replace(anchor.clone());
        if let Some((_, at)) = anchor {
            shell.scroll("timeline").handle.set_offset(point(px(0.), px(-(at as f32 * 36. - 300.).max(0.))));
        }
        cx.notify();
    });
    cx.background_executor().timer(Duration::from_millis(300)).await;
    send(cx, vec![]);
    let row_was = row_at(cx);
    let mut row_now = None;
    for back in [-1.0, -3.0, -7.0, -14.0, -30.0] {
        let _ = window.update(cx, |shell, _, cx| {
            shell.timeline_pan = back;
            cx.notify();
        });
        cx.background_executor().timer(Duration::from_millis(400)).await;
        send(cx, vec![]);
        row_now = row_at(cx);
        if row_now.map(|a| a.0) != row_was.map(|b| b.0) {
            break;
        }
    }
    let _ = window.update(cx, |shell, _, cx| {
        shell.timeline_pan = 0.0;
        shell.close_task(cx);
        shell.task_group = model::TaskGroup::State;
        (shell.page, shell.scope) = (page, scope.clone());
    });
    let steady = matches!((row_was, row_now), (Some(b), Some(a)) if a.0 != b.0 && (a.1 - b.1).abs() < 1.0);
    check("moving through time keeps the open task's row still on the timeline", open.is_some() && steady);
    // A finished task stays on the timeline while it is open, wherever the window is.
    let (stays, was) = window.update(cx, |shell, _, cx| {
        shell.page = Page::Tasks;
        shell.scope = Default::default();
        shell.task_group = model::TaskGroup::Timeline;
        // One closed by a commit in the last day, so it is on the chart before the move.
        let id = shell.shared().world.lock().ok().and_then(|w| {
            let recent = std::time::SystemTime::now() - Duration::from_secs(86_400);
            w.shipped
                .iter()
                .filter(|c| !c.task.is_empty() && c.at > recent)
                .find(|c| w.project(&c.project).and_then(|p| p.find_task(&c.task)).is_some_and(|t| t.state == model::TaskState::Done && t.fork.is_none()))
                .map(|c| (c.project.clone(), c.task.clone()))
        });
        // Only the selection: opening the panel would also change the review it shows.
        let was = shell.task.replace(id.clone().unwrap_or_default());
        shell.timeline_pan = -600.0;
        cx.notify();
        (id.is_some(), was)
    }).unwrap_or((false, None));
    for _ in 0..3 {
        cx.background_executor().timer(Duration::from_millis(300)).await;
        send(cx, vec![]);
    }
    let still = window.update(cx, |shell, _, cx| {
        let anchor = shell.timeline_anchor.take();
        shell.timeline_pan = 0.0;
        shell.task = was;
        shell.task_group = model::TaskGroup::State;
        (shell.page, shell.scope) = (page, scope.clone());
        cx.notify();
        anchor.is_some()
    }).unwrap_or(false);
    check("an open finished task keeps its row when the timeline moves far from its dates", stays && still);
    if !steady { println!("      {row_was:?} {row_now:?}"); }
    // A commit mark's tooltip is a card that lists what the commit changed.
    let ready = window.update(cx, |shell, _, cx| {
        (shell.page, shell.scope, shell.task_group) = (Page::Tasks, Default::default(), model::TaskGroup::Timeline);
        (shell.timeline_scale, shell.timeline_pan) = (1.0, 0.0);
        shell.commit_card.replace(None);
        cx.notify();
    });
    send(cx, vec![]);
    // A row is built only near the list's view, the simulation moves rows as it runs, and a
    // tooltip opens a moment after the pointer stops: each hover follows its mark until its card opens.
    let in_view = |shell: &Shell, row: usize, x: f32| {
        let (rows, area) = (shell.scroll("timeline").handle, shell.timeline_box.get());
        let at = point(area.origin.x + px(x), rows.bounds().origin.y + rows.offset().y + px(row as f32 * 36. + 18.));
        (at.y > rows.bounds().top() && at.y < rows.bounds().bottom()).then_some(at)
    };
    let commit_card = |cx: &mut gpui::AsyncApp| window.update(cx, |shell, _, _| shell.commit_card.borrow().clone()).ok().flatten();
    // A commit written well before it reached main: a ring, a line and a filled mark.
    let waited = |m: &&(usize, Option<f32>, Option<f32>, bool)| m.1.is_some_and(|x| x > 0.) && m.2.is_some();
    // Scrolled so the first such commit's row is in view.
    let _ = window.update(cx, |shell, _, cx| {
        let first = shell.timeline_marks.borrow().iter().find(waited).copied();
        if let Some((row, ..)) = first {
            shell.scroll("timeline").handle.set_offset(point(px(0.), px(-(row as f32 * 36. - 200.).max(0.))));
        }
        cx.notify();
    });
    let shows_commit = |shell: &Shell| shell.commit_card.borrow().is_some();
    let at = point_until(
        window,
        cx,
        "the first commit that waited to land, and its card",
        |shell| {
            let (row, x, ..) = shell.timeline_marks.borrow().iter().find(waited).copied()?;
            in_view(shell, row, x?)
        },
        shows_commit,
    )
    .await;
    snap(cx, "commit-tip");
    let card = commit_card(cx);
    let alone = window.update(cx, |shell, _, _| shell.timeline_marks.borrow().iter().any(|m| m.1.is_some() && m.2.is_none()));
    let alone = alone.unwrap_or(false);
    // A fork's commit that has not landed: a ring alone, whose tooltip names the fork.
    let in_fork = |m: &&(usize, Option<f32>, Option<f32>, bool)| m.3 && m.1.is_none() && m.2.is_some_and(|x| x > 0.);
    let _ = window.update(cx, |shell, _, cx| {
        let first = shell.timeline_marks.borrow().iter().find(in_fork).copied();
        if let Some((row, ..)) = first {
            shell.scroll("timeline").handle.set_offset(point(px(0.), px(-(row as f32 * 36. - 200.).max(0.))));
        }
        shell.commit_card.replace(None);
        cx.notify();
    });
    // From blank space, not straight from the first mark: going from a mark whose card is open to
    // another left the second card unopened under load.
    let ring = point_until(
        window,
        cx,
        "the first fork commit's ring, and its card",
        |shell| {
            let (row, _, x, _) = shell.timeline_marks.borrow().iter().find(in_fork).copied()?;
            in_view(shell, row, x?)
        },
        shows_commit,
    )
    .await;
    snap(cx, "fork-commit-tip");
    let waits = commit_card(cx);
    // Commits minutes apart on one task draw marks over each other: one target whose card lists each.
    hold(cx, true);
    let _ = window.update(cx, |shell, _, cx| {
        shell.shared().update(|w| demo::stack_commits(w, 2));
        shell.stack_card.replace(None);
        cx.notify();
    });
    send(cx, vec![]);
    let stacked = |shell: &Shell| {
        let marks = shell.timeline_marks.borrow();
        marks.iter().find_map(|a| {
            let x = a.1?;
            let near = |b: &(usize, Option<f32>, Option<f32>, bool)| b.1.is_some_and(|y| (y - x).abs() < 10.);
            marks.iter().any(|b| !std::ptr::eq(a, b) && b.0 == a.0 && near(b)).then_some((a.0, x))
        })
    };
    let _ = window.update(cx, |shell, _, cx| {
        if let Some((row, _)) = stacked(shell) {
            shell.scroll("timeline").handle.set_offset(point(px(0.), px(-(row as f32 * 36. - 200.).max(0.))));
        }
        cx.notify();
    });
    let stack_at = point_until(
        window,
        cx,
        "commit marks too close to point at one, and their card",
        |shell| {
            let (row, x) = stacked(shell)?;
            in_view(shell, row, x)
        },
        |shell| shell.stack_card.borrow().is_some(),
    )
    .await;
    snap(cx, "stacked-commits-tip");
    let stack = window.update(cx, |shell, _, _| shell.stack_card.borrow().clone()).ok().flatten();
    hold(cx, false);
    check(
        "commit marks too close to point at one share a tooltip that lists each commit",
        stack.as_ref().is_some_and(|cards| cards.len() >= 3 && cards.iter().all(|c| !c.written.is_empty())),
    );
    if stack.is_none() { println!("      at {stack_at:?}"); }
    // The demo's two releases, hours apart, are two lines under one label in their project's header row.
    let _ = window.update(cx, |shell, _, cx| {
        shell.scroll("timeline").handle.set_offset(point(px(0.), px(0.)));
        shell.release_card.replace(None);
        cx.notify();
    });
    let label = point_until(
        window,
        cx,
        "the first release label, and its card",
        |shell| {
            let (row, x, ..) = shell.timeline_releases.borrow().first().cloned()?;
            in_view(shell, row, x + 14.)
        },
        |shell| shell.release_card.borrow().is_some(),
    )
    .await;
    snap(cx, "release-tip");
    let merged = window.update(cx, |shell, _, _| shell.timeline_releases.borrow().iter().any(|r| r.2 == "v2.3.0" && r.3 == 1));
    let released = window.update(cx, |shell, _, _| shell.release_card.borrow().clone()).ok().flatten();
    // A click on the merged label shows the tasks of its newest tag.
    if let Some(at) = label {
        click(cx, f32::from(at.x), f32::from(at.y));
    }
    let picked = window.update(cx, |shell, _, _| shell.task_release.clone()).ok().flatten();
    let _ = window.update(cx, |shell, _, cx| {
        shell.task_release = None;
        shell.task_group = model::TaskGroup::State;
        (shell.page, shell.scope) = (page, scope.clone());
        cx.notify();
    });
    check(
        "a commit mark's tooltip says how many files the commit changed and which",
        ready.is_ok() && card.as_ref().is_some_and(|c| c.files.as_deref().is_some_and(|f| f.contains(" file")) && !c.rows.is_empty()),
    );
    if card.is_none() { println!("      at {at:?}"); }
    check(
        "a commit that waited to land has a ring, a line and a filled mark and says since when; one committed on main a mark alone",
        alone && card.as_ref().is_some_and(|c| c.shipped.first().is_some_and(|s| s.starts_with("On main since "))),
    );
    check(
        "a fork's commit that has not landed is a ring whose tooltip names the fork",
        waits.as_ref().is_some_and(|c| c.shipped.first().is_some_and(|s| s.starts_with("In fork ") && s.ends_with(", not landed"))),
    );
    if waits.is_none() { println!("      at {ring:?}"); }
    check(
        "close releases are lines under one label whose tooltip lists each tag, newest first",
        merged.unwrap_or(false)
            && released.as_ref().is_some_and(|l| l.len() == 2 && l[0].starts_with("v2.3.0 · ") && l[1].starts_with("v2.2.1 · ")),
    );
    if released.is_none() { println!("      at {label:?}"); }
    // A reopen coop refused offers a follow-up task: Cancel puts it away, and two presses file one task.
    let followup = window.update(cx, |shell, _, cx| {
        let key = (usize::MAX, 0, 0);
        let offered = model::FollowUp {
            project: "atlas-api".into(),
            dir: String::new(),
            closed: "2026-01-01-gone".into(),
            title: "Check project tools".into(),
            queue: String::new(),
            path: String::new(),
            feedback: "Add a Fix missing tools button.".into(),
            state: model::FollowUpState::Offered,
        };
        let count = |shell: &Shell| shell.demo.world.lock().map(|w| w.project("atlas-api").map_or(0, |p| p.tasks.len())).unwrap_or(0);
        shell.followups.insert(key, offered.clone());
        shell.cancel_followup(key, cx);
        let cancelled = !shell.followups.contains_key(&key);
        shell.followups.insert(key, offered);
        let before = count(shell);
        shell.create_followup(key, cx);
        shell.create_followup(key, cx);
        let made = matches!(shell.followups.get(&key).map(|f| &f.state), Some(model::FollowUpState::Made(id)) if !id.is_empty());
        // A filed one is not put away by Cancel.
        shell.cancel_followup(key, cx);
        let kept = shell.followups.remove(&key).is_some();
        shell.toast = None;
        (cancelled, made && kept, count(shell) - before)
    });
    check(
        "a refused reopen's follow-up task is put away by Cancel, and two presses file it once",
        followup.is_ok_and(|(cancelled, made, added)| cancelled && made && added == 1),
    );
    check(
        "a click on a merged release label shows the tasks of its newest tag",
        picked == Some(model::ReleasePick::Tag("atlas-api".into(), "v2.3.0".into())),
    );
    // A reply written under an agent's note goes out with the next message to that agent.
    let _ = window.update(cx, |shell, _, cx| {
        shell.show_agent("atlas-api", cx);
        let ptr = shell.project_threads.get("atlas-api").map(|t| t.key()).unwrap_or(0);
        shell.note_drafts.push((ptr, "a.py:3".to_string(), "This can be empty".to_string(), "Then refuse it".to_string()));
        shell.send_agent(cx);
    });
    send(cx, Vec::new());
    let replied = window.update(cx, |shell, _, _| (shell.project_threads.get("atlas-api").is_some_and(|t| t.items().iter().any(|i| matches!(i, acp::Item::You(text) if text.contains("About your note on `a.py:3`") && text.contains("Then refuse it")))), shell.note_drafts.is_empty())).unwrap_or((false, false));
    check("a reply to an agent's note goes out with the next message and is then forgotten", replied == (true, true));
    // Return while the agent works queues the message; each goes out after an answer, in order,
    // to its own conversation even when the drawer shows another project.
    let queued = window
        .update(cx, |shell, window, cx| {
            let busy = acp::Thread::shown(vec![acp::Item::You("Start".into())], acp::State::Working);
            shell.project_threads.insert("atlas-api".into(), busy.clone());
            shell.show_agent("atlas-api", cx);
            for text in ["First follow-up", "Second follow-up"] {
                shell.agent_input.update(cx, |i, cx| i.set_text(text, cx));
                shell.send_agent(cx);
            }
            let to = crate::queue::To::Agent("atlas-api".into());
            let held = shell.queues.line(&to).map(|l| l.items.len());
            let cleared = shell.agent_input.read(cx).text().is_empty();
            // The real composer accepts a new screenshot and restores the draft it displaced.
            let id = shell.queues.line(&to).and_then(|l| l.items.first()).map(|m| m.id).unwrap_or_default();
            shell.agent_input.update(cx, |i, cx| i.set_text("Another thought", cx));
            shell.edit_queued(to.clone(), id, window, cx);
            let loaded = shell.agent_input.read(cx).text() == "First follow-up";
            shell.attach_files(vec!["/tmp/queued-screen.png".into()], 1, cx);
            shell.send_agent(cx);
            let edited = loaded
                && shell.agent_input.read(cx).text() == "Another thought"
                && shell.agent_files.is_empty()
                && shell.queues.get(&to, id).is_some_and(|m| m.text.contains("[@queued-screen.png]") && m.files.len() == 1);
            shell.edit_queued(to.clone(), id, window, cx);
            shell.agent_input.update(cx, |i, cx| i.set_text("Discard this", cx));
            shell.cancel_queue_edit(&to, cx);
            let cancelled =
                shell.agent_input.read(cx).text() == "Another thought" && shell.queues.get(&to, id).is_some_and(|m| m.files.len() == 1);
            shell.edit_queued(to.clone(), id, window, cx);
            shell.agent_input.update(cx, |i, cx| i.set_text("First follow-up", cx));
            shell.send_agent(cx);
            shell.agent_input.update(cx, |i, cx| i.set_text("", cx));
            // Kept with the drafts: after a restart the line waits for a press.
            let saved = serde_json::from_str::<serde_json::Value>(&shell.drafts_text(cx)).unwrap_or_default();
            // Only the queued lines: the other drafts read back would change later checks.
            let text = serde_json::json!({"queued": saved["queued"]}).to_string();
            let kept = std::mem::take(&mut shell.queues);
            shell.read_drafts(&text);
            shell.read_drafts(&text);
            let back = shell.queues.line(&to).is_some_and(|l| l.items.len() == 2 && l.paused.is_some());
            shell.queues = kept;
            let other = {
                let world = shell.shared().world.lock().unwrap_or_else(|e| e.into_inner());
                world.projects.iter().find(|p| p.name != "atlas-api").map(|p| p.name.clone())
            };
            if let Some(other) = other {
                shell.show_agent(&other, cx);
            }
            busy.push(acp::Item::Agent("Done.".into()));
            (busy, held == Some(2) && cleared && back && edited && cancelled)
        })
        .ok();
    // The frame timer does not run here: deliver as each frame would, once per answer.
    for _ in 0..3 {
        let _ = window.update(cx, |shell, _, cx| shell.deliver_queued(cx));
    }
    let delivered = queued.as_ref().is_some_and(|(busy, held)| {
        let said: Vec<String> = busy.items().iter().filter_map(|i| match i { acp::Item::You(t) => Some(t.clone()), _ => None }).collect();
        *held && said == ["Start", "First follow-up", "Second follow-up"]
    });
    check("a message sent while the agent works is queued and goes out after its answer, in order", delivered);
    if !delivered {
        let said = queued.as_ref().map(|(busy, held)| (*held, busy.items().len()));
        println!("      {said:?}");
    }
    // A conversation of 2,000 messages draws only the rows near the view, at its end and at its start.
    let kept = window
        .update(cx, |shell, _, cx| {
            let items = (0..1_000)
                .flat_map(|n| [acp::Item::You(format!("Question {n}?")), acp::Item::Agent(format!("Answer {n}.\n\n- A point."))])
                .collect();
            let kept = shell.project_threads.insert("atlas-api".into(), acp::Thread::shown(items, acp::State::Waiting));
            shell.show_agent("atlas-api", cx);
            kept
        })
        .ok()
        .flatten();
    for _ in 0..3 {
        send(cx, Vec::new());
    }
    let at_end = window.update(cx, |shell, _, _| shell.talk_drawn.get()).unwrap_or_default();
    let _ = window.update(cx, |shell, _, cx| shell.step_talk(false, "start", cx));
    for _ in 0..3 {
        send(cx, Vec::new());
    }
    let at_start = window.update(cx, |shell, _, _| shell.talk_drawn.get()).unwrap_or_default();
    check(
        "a long conversation draws only the rows near the view",
        (1..80).contains(&at_end.0) && at_end.1 > 1_800 && (1..80).contains(&at_start.0) && at_start.1 == 0,
    );
    if !(1..80).contains(&at_end.0) || !(1..80).contains(&at_start.0) {
        println!("      drew {at_end:?} at the end, {at_start:?} at the start");
    }
    let _ = window.update(cx, |shell, _, _| {
        if let Some(t) = kept {
            shell.project_threads.insert("atlas-api".into(), t);
        }
    });
    // An agent's note is stored once, even after its line moved with the diff and the
    // conversation is read again.
    let notes = window
        .update(cx, |shell, _, _| {
            let key = ("atlas-api".to_string(), "notes-once".to_string());
            let landing = ui::Landing::Fork { project: key.0.clone(), name: key.1.clone() };
            let thread = acp::Thread::shown(vec![acp::Item::Agent("Read it.\n\n```review\nnote a.py:3: This name can be empty.\n```".into())], acp::State::Waiting);
            shell.fork_threads.insert(key.clone(), thread.clone());
            shell.take_answers_now();
            if let Some(c) = shell.comments.get_mut(&landing).map(Arc::make_mut).and_then(|l| l.first_mut()) {
                c.line = 9;
            }
            thread.push(acp::Item::Agent("Anything else?".into()));
            shell.take_answers_now();
            let count = shell.comments.get(&landing).map(|l| l.iter().filter(|c| c.noted).count()).unwrap_or(0);
            shell.fork_threads.remove(&key);
            shell.comments.remove(&landing);
            count
        })
        .unwrap_or(0);
    check("an agent's note is kept once after its line moves and the conversation is read again", notes == 1);
    let _ = window.update(cx, |shell, _, cx| {
        shell.agent_open = None;
        cx.notify();
    });
    send(cx, Vec::new());
    // A first read leaves findings that are the person's to send on or dismiss.
    let _ = window.update(cx, |shell, _, cx| shell.first_read(cx));
    send(cx, Vec::new());
    let found = |cx: &mut gpui::AsyncApp| {
        window.update(cx, |shell, _, _| shell.open_comments().iter().filter(|c| c.suggested).count()).unwrap_or(0)
    };
    let had = found(cx);
    let _ = window.update(cx, |shell, _, cx| {
        let at = shell.open_comments().iter().position(|c| c.suggested).unwrap_or(0);
        shell.take_suggestion(at, cx)
    });
    send(cx, Vec::new());
    let taken = window
        .update(cx, |shell, _, _| shell.open_comments().iter().filter(|c| c.state() == model::ThreadState::Draft).count())
        .unwrap_or(0);
    check("a first read's finding becomes the person's comment when taken", had == 2 && found(cx) == 1 && taken == 1);
    let _ = window.update(cx, |shell, _, cx| {
        while let Some(at) = shell.open_comments().iter().position(|c| c.suggested || c.state() == model::ThreadState::Draft) {
            shell.remove_comment(at, cx);
        }
    });
    send(cx, Vec::new());
    check("a thread can be resolved", thread(cx) == Some((1, model::ThreadState::Resolved, 1, false)));
    let _ = window.update(cx, |shell, _, cx| shell.resolve_comment(0, cx));
    snap(cx, "fork-asked");
    let mut waited = 0;
    while !fork(cx).1.is_some_and(|a| a.answered) && waited < 80 {
        cx.background_executor().timer(Duration::from_millis(500)).await;
        waited += 1;
    }
    send(cx, Vec::new());
    let after = comments(cx).1;
    check(
        "when the agent answers, the fork is ready again and the comment says its line changed",
        !fork(cx).0 && fork(cx).1.is_some_and(|a| a.answered) && after.len() == 1 && after[0].row.is_none() && after[0].sent.is_some(),
    );
    snap(cx, "fork-answered");
    cx.update(|cx| cx.write_to_clipboard(before.unwrap_or_else(|| gpui::ClipboardItem::new_string(String::new()))));

    // What the model reads out of text coop prints.
    // The timeline: a sideways scroll moves through time wherever the pointer is, an up-down one
    // does not, and a drag moves the chart without opening the task under the pointer.
    let _ = window.update(cx, |shell, _, cx| {
        shell.close_task(cx);
        shell.go(Page::Tasks, cx);
        shell.task_group = model::TaskGroup::Timeline;
        cx.notify();
    });
    send(cx, Vec::new());
    send(cx, Vec::new());
    let chart = window.update(cx, |shell, _, _| shell.timeline_box.get()).unwrap_or_default();
    let pan = |cx: &mut gpui::AsyncApp| window.update(cx, |shell, _, _| shell.timeline_pan).unwrap_or(0.0);
    let wheel = |cx: &mut gpui::AsyncApp, x: gpui::Pixels, by: (f32, f32)| {
        send(
            cx,
            vec![PlatformInput::Scroll(gpui::ScrollEvent {
                position: point(x, chart.bottom() + px(120.)),
                delta: gpui::ScrollDelta::Pixels(point(px(by.0), px(by.1))),
                modifiers: Modifiers::default(),
                touch_phase: gpui::TouchPhase::Moved,
                source: Default::default(),
            })],
        );
    };
    wheel(cx, chart.left() + px(200.), (0., -60.));
    let up_down = pan(cx);
    wheel(cx, chart.left() - px(80.), (-60., 8.));
    let over_titles = pan(cx);
    wheel(cx, chart.left() + px(200.), (-60., 0.));
    let over_chart = pan(cx);
    check(
        "a sideways scroll moves the timeline through time anywhere, and an up-down one does not",
        chart.size.width > px(100.) && up_down == 0.0 && over_titles > 0.0 && over_chart > over_titles,
    );
    {
        let (from, to, modifiers) = (
            point(chart.left() + px(200.), chart.bottom() + px(120.)),
            point(chart.left() + px(120.), chart.bottom() + px(120.)),
            Modifiers::default(),
        );
        send(
            cx,
            vec![
                PlatformInput::MouseMove(MouseMoveEvent { position: from, pressed_button: None, modifiers }),
                PlatformInput::MouseDown(MouseDownEvent {
                    button: MouseButton::Left,
                    position: from,
                    modifiers,
                    click_count: 1,
                    first_mouse: false,
                }),
                PlatformInput::MouseMove(MouseMoveEvent { position: to, pressed_button: Some(MouseButton::Left), modifiers }),
                PlatformInput::MouseUp(MouseUpEvent { button: MouseButton::Left, position: to, modifiers, click_count: 1 }),
            ],
        );
    }
    check("a drag over the chart moves it and opens no task", pan(cx) > over_chart && !state(cx).1);

    // A list inside a scrolling page. The wheel moves the list under the pointer and leaves the
    // page where it is, a list at its end keeps the gesture, and the next gesture moves the page.
    {
        // Every project, so the map is taller than the window and the page has somewhere to go.
        let was = window.update(cx, |shell, _, cx| (std::mem::take(&mut shell.scope), shell.go(Page::Network, cx)).0).unwrap_or_default();
        send(cx, Vec::new());
        send(cx, Vec::new());
        let (list, page) =
            window.update(cx, |shell, _, _| (shell.scroll("net-log").handle, shell.scroll("network").handle)).unwrap_or_default();
        let over = list.bounds().center();
        let at = |h: &gpui::ScrollHandle| f32::from(h.offset().y);
        let event = |dy: f32, touch_phase: gpui::TouchPhase| {
            PlatformInput::Scroll(gpui::ScrollEvent {
                position: over,
                delta: gpui::ScrollDelta::Pixels(point(px(0.), px(dy))),
                modifiers: Modifiers::default(),
                touch_phase,
                source: Default::default(),
            })
        };
        let turn = |cx: &mut gpui::AsyncApp, dy: f32, touch_phase: gpui::TouchPhase| send(cx, vec![event(dy, touch_phase)]);
        let room = (f32::from(list.max_offset().y), f32::from(page.max_offset().y));
        let right = f32::from(list.bounds().right());
        let header = f32::from(list.bounds().top()) - 23.;
        click(cx, right - 28., header);
        send(cx, vec![]);
        let older = at(&list);
        click(cx, right - 56., header);
        send(cx, vec![]);
        check("Connections pages forward and back without moving Network", older < -46. && at(&list) == 0. && at(&page) == 0.);
        turn(cx, -40., gpui::TouchPhase::Started);
        turn(cx, -40., gpui::TouchPhase::Moved);
        let first = (at(&list), at(&page));
        // Offscreen rows still count toward the full range of the scrollbar.
        let mut turns = 0;
        while at(&list) > 0.5 - f32::from(list.max_offset().y) && turns < 100 {
            turn(cx, -400., gpui::TouchPhase::Moved);
            turns += 1;
        }
        if turns == 100 {
            println!("     the list never reached its last row: at {} of {}", at(&list), f32::from(list.max_offset().y));
        }
        // A held gesture ends after 3 s without an event, and under load one turn and its two
        // draws can take that long. So the turn that reaches the end and the turns past it go
        // together, as a trackpad sends them: back up a row, which only the list can do, then
        // down to the end and past it.
        send(cx, vec![event(100., gpui::TouchPhase::Moved), event(-400., gpui::TouchPhase::Moved), event(-400., gpui::TouchPhase::Moved)]);
        let (ended, end) = ((at(&list), at(&page)), -f32::from(list.max_offset().y));
        turn(cx, 0., gpui::TouchPhase::Ended);
        turn(cx, -40., gpui::TouchPhase::Started);
        turn(cx, -40., gpui::TouchPhase::Moved);
        let next = (at(&list), at(&page));
        turn(cx, 0., gpui::TouchPhase::Ended);
        // Back up, pointer still over the list: the list goes first, as it is the one that can.
        turn(cx, 40., gpui::TouchPhase::Started);
        turn(cx, 40., gpui::TouchPhase::Moved);
        let back = (at(&list), at(&page));
        let ok = room.0 > 100.
            && room.1 > 100.
            && first.0 <= -70.
            && first.1 == 0.
            && (ended.0 - end).abs() < 1.
            && ended.1 == 0.
            && next.0 == ended.0
            && next.1 <= -70.
            && back.0 > next.0
            && back.1 == next.1;
        check("the wheel moves a list inside a page alone, and the page on the next gesture once the list is at its end", ok);
        if !ok {
            println!("      room {room:?} first {first:?} ended {ended:?} end {end} next {next:?} back {back:?}");
        }
        let _ = window.update(cx, |shell, _, cx| (shell.scope = was, cx.notify()));
    }
    // A task with many commits: its Changes list scrolls inside its card, the sections under it
    // keep their room, and the last commit can be reached and opened.
    {
        let found = window.update(cx, |shell, _, cx| {
            let found = shell.shared().world.lock().ok().and_then(|mut w| {
                let (project, task) = w.shipped.iter().find(|c| !c.task.is_empty()).map(|c| (c.project.clone(), c.task.clone()))?;
                w.project(&project)?.find_task(&task)?;
                let one = w.shipped.iter().find(|c| c.task == task)?.clone();
                w.shipped.retain(|c| c.task != task);
                for i in 0..12 {
                    w.shipped.push(model::Shipped { sha: format!("{:040x}", i + 1), subject: format!("Change {}", i + 1), ..one.clone() });
                }
                // As `Shared::update` marks a change.
                w.revision += 1;
                Some((project, task))
            });
            if let Some((project, task)) = &found {
                shell.go(Page::Tasks, cx);
                shell.open_task(project, task, cx);
            }
            found
        }).ok().flatten();
        send(cx, Vec::new());
        send(cx, Vec::new());
        let (list, body) =
            window.update(cx, |shell, _, _| (shell.scroll("task-changes").handle, shell.scroll("task-body").handle)).unwrap_or_default();
        let (shown, room, under) = (f32::from(list.bounds().size.height), f32::from(list.max_offset().y), f32::from(body.bounds().size.height));
        snap(cx, "task-changes");
        let over = list.bounds().center();
        for touch_phase in [gpui::TouchPhase::Started, gpui::TouchPhase::Moved, gpui::TouchPhase::Moved, gpui::TouchPhase::Ended] {
            send(
                cx,
                vec![PlatformInput::Scroll(gpui::ScrollEvent {
                    position: over,
                    delta: gpui::ScrollDelta::Pixels(point(px(0.), px(if touch_phase == gpui::TouchPhase::Ended { 0. } else { -400. }))),
                    modifiers: Modifiers::default(),
                    touch_phase,
                    source: Default::default(),
                })],
            );
        }
        send(cx, Vec::new());
        let at_end = (f32::from(list.offset().y) + room).abs() < 1.;
        snap(cx, "task-changes-end");
        // A row's place is where it was laid out, before the list's scroll moves it.
        let last = list.bounds_for_item(11).map(|b| b.center() + list.offset());
        if let Some(at) = last {
            click(cx, f32::from(at.x), f32::from(at.y));
        }
        let opened = window
            .update(cx, |s, _, _| matches!(&s.landing, Some(ui::Landing::Commit { sha, .. }) if *sha == format!("{:040x}", 12)))
            .unwrap_or(false);
        let ok = found.is_some() && (shown - 234.).abs() < 2. && room > 300. && under > 200. && at_end && opened;
        check("a task's long Changes list scrolls inside its card, and its last commit opens", ok);
        if !ok {
            println!("      found {found:?} shown {shown} room {room} under {under} at_end {at_end} last {last:?} opened {opened}");
        }
        let _ = window.update(cx, |shell, _, cx| shell.close_task(cx));
    }
    let lines: Vec<String> = [
        "Checking the changes after rebasing onto main",
        "  Running: make check",
        "ok",
        "--- FAIL: TestX",
        "Changes in fork x",
        "✗ Project checks failed for fork x",
    ]
    .iter()
    .map(|l| l.to_string())
    .collect();
    let read = model::read_checks(&lines, Some(1));
    check(
        "a failed check run reads as a passed rebase and failed project checks",
        read.rebase == model::StepState::Passed && read.gate == model::StepState::Failed && read.gate_lines == (2..4),
    );
    let conflict: Vec<String> =
        ["✗ Fork x conflicts with main", "      Project checks did not run."].iter().map(|l| l.to_string()).collect();
    let read = model::read_checks(&conflict, Some(1));
    check(
        "a conflict reads as a failed rebase and checks that did not run",
        read.rebase == model::StepState::Failed && read.gate == model::StepState::NotRun && read.conflict,
    );
    let merge: Vec<String> = [
        "Merge fork x into main",
        "Rebasing onto main",
        "Running project checks",
        "  Running lint: make lint",
        "0 issues.",
        "  ✓ lint passed in 3s",
        "  Running test: go test ./...",
        "--- FAIL: TestX",
        "  ✗ test failed in 41s, exit code 2",
        "✗ Project checks failed for fork x",
    ]
    .iter()
    .map(|l| l.to_string())
    .collect();
    let read = model::read_checks(&merge, Some(1));
    let named = read.checks.iter().map(|c| (c.name.as_str(), c.command.as_str(), c.state, c.exit, c.lines.clone())).collect::<Vec<_>>();
    check(
        "a merge's named checks read one by one, each with its own output and result",
        read.gate == model::StepState::Failed
            && named
                == vec![
                    ("lint", "make lint", model::StepState::Passed, Some(0), 4..5),
                    ("test", "go test ./...", model::StepState::Failed, Some(2), 7..8),
                ],
    );
    let running: Vec<String> = merge[..8].to_vec();
    let read = model::read_checks(&running, None);
    check(
        "a named check still running reads as running, the one before it as passed",
        read.checks.iter().map(|c| c.state).eq([model::StepState::Passed, model::StepState::Running]),
    );
    let json = r#"{"checks":{"configured":true,"state":"failed","list":[{"name":"lint","command":"make lint","state":"passed","exit_code":0,"duration_ms":3000},{"name":"test","command":"go test ./...","state":"failed","exit_code":2,"duration_ms":41000,"output":"--- FAIL: TestX\n","output_truncated":true}]}}"#;
    let read = model::read_check_run(&[], Some(1), Some(json));
    check(
        "a review's JSON gives each check its result, time and kept output",
        read.gate == model::StepState::Failed
            && read.checks.len() == 2
            && read.checks[1].exit == Some(2)
            && read.checks[1].ms == Some(41000)
            && read.checks[1].output == vec!["--- FAIL: TestX".to_string()]
            && read.checks[1].truncated,
    );
    check(
        "a change's five squares keep one for the smaller side",
        model::diff_blocks(48, 4) == (4, 1) && model::diff_blocks(1, 1) == (1, 1) && model::diff_blocks(0, 0) == (0, 0),
    );
    let argv = |editor: &str| model::editor_argv(&live::shell_split(editor), "/p/a.go", 12);
    check(
        "each editor gets the line the way it reads one",
        argv("code --wait") == (vec!["code".into(), "--goto".into(), "/p/a.go:12".into()], false)
            && argv("zed") == (vec!["zed".into(), "/p/a.go:12".into()], false)
            && argv("idea") == (vec!["idea".into(), "--line".into(), "12".into(), "/p/a.go".into()], false)
            && argv("nvim") == (vec!["nvim".into(), "+12".into(), "/p/a.go".into()], true)
            && argv("'/Apps/My Editor' -n").0 == vec!["/Apps/My Editor".to_string(), "-n".into(), "/p/a.go".into()],
    );

    // A host name comes from what a box tried to reach, so it must never be
    // able to end the command it is passed to.
    let hostile = vec!["coop".to_string(), "net".to_string(), "blocked".to_string(), "x.io'; touch /tmp/owned #".to_string()];
    let script = model::terminal_script("/usr/bin", "/tmp/it's here", &hostile);
    let last = script.lines().last().unwrap_or("");
    check(
        "a hostile argument stays one quoted argument",
        last == r#"coop net blocked 'x.io'\''; touch /tmp/owned #'"# && script.contains(r#"cd '/tmp/it'\''s here'"#),
    );

    // The console's hidden terminal: the command sees a terminal, its question shows before it
    // is answered, and the typed line reaches it.
    {
        use std::io::Write;
        let ask = vec![
            "/bin/sh".to_string(),
            "-c".to_string(),
            "test -t 0 && test -t 1 && echo terminal; printf '\\033[1mAnswer?\\033[0m [y/N] '; read x; echo \"got $x\"; exit 3".to_string(),
        ];
        let text = std::sync::Arc::new(std::sync::Mutex::new(live::ConsoleText::default()));
        let ok = match live::spawn_in_terminal("/tmp", &ask) {
            Ok((child, terminal, _run)) => {
                let mut keys = terminal.try_clone().ok();
                let reader = {
                    let text = text.clone();
                    std::thread::spawn(move || live::read_terminal(child, terminal, &text))
                };
                let asked = (0..100).any(|_| {
                    std::thread::sleep(std::time::Duration::from_millis(20));
                    text.lock().unwrap().partial == "Answer? [y/N] "
                });
                if let Some(keys) = keys.as_mut() {
                    let _ = keys.write_all(b"yes\n");
                }
                let _ = reader.join();
                let t = text.lock().unwrap();
                asked
                    && t.lines.first().map(String::as_str) == Some("terminal")
                    && t.lines.iter().any(|l| l == "got yes")
                    && t.exit == Some(3)
            }
            Err(_) => false,
        };
        check("a console command sees a terminal, shows its question and takes the typed answer", ok);
    }
    // A click in the message box under a task puts the caret where the pointer is.
    {
        let _ = window.update(cx, |shell, _, cx| {
            shell.page = Page::Tasks;
            shell.scope = Default::default();
            shell.task_group = model::TaskGroup::State;
            shell.open_task_titled("Store API keys hashed", cx);
            shell.thread_input.update(cx, |i, cx| i.set_text("one two three four five", cx));
            // A toast from the simulation (the super agent's review, say) sits over the box's left half.
            shell.toast = None;
        });
        // The clicks below land at fixed points, so the box must be drawn under both, holding its
        // text, with no toast over it: a simulated agent can raise one while the window draws.
        let drawn = |cx: &mut gpui::AsyncApp| {
            window.update(cx, |shell, _, cx| (shell.thread_input.read(cx).drawn(), shell.toast.as_ref().map(|t| t.text.clone()))).ok()
        };
        let laid_out = draw_until(any, cx, "the task's message box under (1040, 830) and (1090, 830), holding its text, no toast", |cx| {
            drawn(cx).is_some_and(|(box_, toast)| {
                toast.is_none()
                    && box_.is_some_and(|(bounds, text)| {
                        [1040., 1090.].iter().all(|&x| bounds.contains(&point(px(x), px(830.)))) && text == "one two three four five"
                    })
            })
        })
        .await;
        if !laid_out {
            println!("     the box and the toast: {:?}", drawn(cx));
        }
        let caret = |cx: &mut gpui::AsyncApp| window.update(cx, |shell, _, cx| shell.thread_input.read(cx).caret()).unwrap_or(999);
        let end = caret(cx);
        snap(cx, "composer");
        click(cx, 1040.0, 830.0);
        let left = window.update(cx, |shell, _, cx| shell.thread_input.read(cx).text()).unwrap_or_default();
        println!("     text after the click: {left:?}");
        let near = caret(cx);
        click(cx, 1090.0, 830.0);
        let far = caret(cx);
        // A drag selects what it passes over, and a click under the text goes to its end.
        let at = |x: f32| point(px(x), px(830.0));
        let modifiers = Modifiers::default();
        send(
            cx,
            vec![
                PlatformInput::MouseMove(MouseMoveEvent { position: at(1040.0), pressed_button: None, modifiers }),
                PlatformInput::MouseDown(MouseDownEvent {
                    button: MouseButton::Left,
                    position: at(1040.0),
                    modifiers,
                    click_count: 1,
                    first_mouse: false,
                }),
                PlatformInput::MouseMove(MouseMoveEvent { position: at(1065.0), pressed_button: Some(MouseButton::Left), modifiers }),
                PlatformInput::MouseMove(MouseMoveEvent { position: at(1090.0), pressed_button: Some(MouseButton::Left), modifiers }),
                PlatformInput::MouseUp(MouseUpEvent { button: MouseButton::Left, position: at(1090.0), modifiers, click_count: 1 }),
            ],
        );
        let picked = window.update(cx, |shell, _, cx| shell.thread_input.read(cx).selected()).unwrap_or_default();
        click(cx, 1040.0, 838.0);
        let under = caret(cx);
        println!("     a drag selected {picked:?}; a click under the text put the caret at {under}");
        check("a drag in a task's message box selects text", picked.len() >= 4);
        check("a click under the text of a message box lands on the nearest character", under == near);
        // The arrow keys move the caret in a focused field.
        click(cx, 1090.0, 830.0);
        let before = caret(cx);
        key(cx, "left");
        key(cx, "left");
        let lefted = caret(cx);
        key(cx, "right");
        let righted = caret(cx);
        println!("     arrows: caret {before}, after two lefts {lefted}, after a right {righted}");
        check("the arrow keys move the caret in a task's message box", lefted + 2 == before && righted + 1 == before);
        println!("     caret: end {end}, after a click at 1040 {near}, at 1090 {far}");
        check("a click in a task's message box moves the caret there", laid_out && near > 0 && near < far && far < end);
    }
    // A reply of several lines goes into the answer field of a blocked task and is drawn.
    {
        let _ = window.update(cx, |shell, _, cx| shell.open_task_titled("Store API keys hashed", cx));
        cx.background_executor().timer(std::time::Duration::from_millis(300)).await;
        let _ = window.update(cx, |shell, window, cx| {
            shell.use_as_answer(
                &std::env::var("COOP_GUI_ANSWER")
                    .ok()
                    .and_then(|f| std::fs::read_to_string(f).ok())
                    .unwrap_or_else(|| "Pick B.\n\n- It reuses the lease.\n- No new lock file.".to_string()),
                window,
                cx,
            )
        });
        cx.background_executor().timer(std::time::Duration::from_millis(400)).await;
        let held = window.update(cx, |shell, _, cx| shell.answer_input.read(cx).text().to_string()).unwrap_or_default();
        check("a reply of several lines becomes the answer without stopping the window", !held.is_empty());
    }
    {
        // What an agent may offer: the wider offers are kept, an option or an unknown word is not.
        let offered = markdown::parse(
            "```actions\nqueue\nstop-queue ledger\nreview quota\nmerge atlas-api/quota\ndecide 2026-01-01-x Pick B\ndecide 2026-01-01-x\nstop-box 1d3c\napprove\nmerge --force\nrm everything\n```",
            None,
        );
        let kinds: Vec<String> = offered
            .iter()
            .flat_map(|b| match b {
                markdown::Block::Actions(o) => o.iter().map(|(k, a)| format!("{k}:{a}")).collect(),
                _ => Vec::new(),
            })
            .collect();
        check(
            "an agent's wider offers are read, and an option or unknown word is dropped",
            kinds
                == [
                    "queue:",
                    "stop-queue:ledger",
                    "review:quota",
                    "merge:atlas-api/quota",
                    "decide:2026-01-01-x Pick B",
                    "stop-box:1d3c",
                    "approve:",
                ],
        );
        // The live state written for the project's agent.
        let state = window
            .update(cx, |shell, _, _| {
                let world = shell.shared().world.lock().unwrap_or_else(|e| e.into_inner());
                let name = world.projects.first().map(|p| p.name.clone()).unwrap_or_default();
                brief::status(&world, &name, &[])
            })
            .unwrap_or_default();
        let folder = std::env::temp_dir().join(format!("coop-gui-brief-{}", std::process::id()));
        let saved = folder.join("saved");
        let _ = std::fs::create_dir_all(&saved);
        let _ = std::fs::write(
            saved.join("abc-2026-01-01-x.json"),
            r#"{"items":[{"kind":"you","text":"hello"},{"kind":"agent","text":"hi there"}]}"#,
        );
        let _ = std::fs::write(saved.join("abc-project.json"), r#"{"items":[{"kind":"you","text":"own"}]}"#);
        let dir = folder.to_string_lossy().to_string();
        brief::write(&dir, &state, &saved.to_string_lossy(), "abc-");
        let read = |f: &str| std::fs::read_to_string(folder.join(brief::FOLDER).join(f)).unwrap_or_default();
        // A fork's copy in the project: none, then current, then behind, read from the files.
        let (ours, theirs) = (folder.join("p/.git/refs/heads/review"), folder.join("f/.git/refs/heads"));
        let _ = std::fs::create_dir_all(&ours);
        let _ = std::fs::create_dir_all(&theirs);
        let _ = std::fs::write(theirs.join("quota"), "aaa\n");
        let (p, f) = (folder.join("p").to_string_lossy().to_string(), folder.join("f").to_string_lossy().to_string());
        let copy = || brief::copies(&p, &[("quota".to_string(), f.clone())]).first().map(|c| c.1);
        let none = copy();
        let _ = std::fs::write(ours.join("quota"), "aaa\n");
        let current = copy();
        let _ = std::fs::write(theirs.join("quota"), "bbb\n");
        check(
            "a context that shrank a lot counts as summarised, a small or steady one does not",
            acp::summarised(400_000, 90_000) && !acp::summarised(400_000, 380_000) && !acp::summarised(12_000, 2_000),
        );
        // A sent review is shown by its parts, in its short form and in the long one sent before.
        let short =
            views::tasks::review_lines("Tighten this up\n#1 on a.py:4: Name this\n#2 question on a.py:9: Why twice?\n#1 reply: thank you");
        let long = views::tasks::review_lines(
            "I reviewed the commits in this fork (x) and I am not merging them yet.\n\nPlease resolve this comment:\n\n#1. `a.py:40` on the line `def f(x):`\nComment: What does it do?\n\nChange only what the comments ask for. Answer every numbered comment in one fenced block named `review`:\n\n```review\n#3 fixed a1b2c3d: moved\n```",
        );
        check(
            "a sent review reads as its parts, short form and long",
            short.as_ref().is_some_and(|l| {
                l.len() == 4
                    && l[0].0.is_empty()
                    && l[1] == ("#1".to_string(), "a.py:4".to_string(), "Name this".to_string())
                    && l[2].1 == "question · a.py:9"
                    && l[3].1 == "your reply"
            }) && long
                .as_ref()
                .is_some_and(|l| l.len() == 1 && l[0] == ("#1".to_string(), "a.py:40".to_string(), "What does it do?".to_string()))
                && views::tasks::review_lines("hello there").is_none(),
        );
        if let (Some(a), Some(b)) = (&short, &long)
            && (a.len() != 4 || b.len() != 1)
        {
            println!("      short {a:?} long {b:?}");
        }
        // What coop asks to be run is read from its own message.
        let asked = "⚠ **Coop could not rebuild this project's box.**\n\nThe reason is in the agent log\\. Fix it, then build it\\.\n\nRun this in this project, on the host:\n\n```\ncoop build --egress filtered\n```";
        check(
            "the command coop asks for is read from its message",
            views::tasks::coop_command(asked, "")
                == Some(vec!["coop".to_string(), "build".to_string(), "--egress".to_string(), "filtered".to_string()])
                && views::tasks::coop_command("Run this:\n\n```\nrm -rf x\n```", "").is_none()
                && views::tasks::coop_command("Run this:\n\n```\ncoop build; rm x\n```", "").is_none(),
        );
        check(
            "a fork's copy in the project is told current from behind",
            (none, current, copy()) == (Some("none"), Some("current"), Some("behind")),
        );
        // What a fork changed since a commit: read with git from the project's copy of its branch.
        {
            let g = folder.join("g");
            let _ = std::fs::create_dir_all(&g);
            let git = |args: &[&str]| {
                std::process::Command::new(live::find("git"))
                    .args(["-c", "user.name=t", "-c", "user.email=t@example.invalid", "-c", "commit.gpgsign=false"])
                    .args(args)
                    .current_dir(&g)
                    .env("PATH", live::child_path())
                    .stdin(std::process::Stdio::null())
                    .output()
                    .map(|o| String::from_utf8_lossy(&o.stdout).trim().to_string())
                    .unwrap_or_default()
            };
            git(&["init", "-q"]);
            let _ = std::fs::write(g.join("a.txt"), "one\n");
            git(&["add", "a.txt"]);
            git(&["commit", "-q", "-m", "first"]);
            let since = git(&["rev-parse", "HEAD"]);
            git(&["checkout", "-q", "-b", "review/x"]);
            let _ = std::fs::write(g.join("a.txt"), "one\ntwo\n");
            git(&["commit", "-q", "-am", "second"]);
            let dir = g.to_string_lossy().to_string();
            let round = live::round_diff(&dir, &since, "x").unwrap_or_default();
            check(
                "a round is what the fork changed since the reviewed commit",
                round.contains("+two")
                    && !round.contains("+one")
                    && live::round_diff(&dir, "not-a-commit", "x").is_none()
                    && live::round_diff(&dir, &since, "-x").is_none(),
            );
        }
        check(
            "the project agent is given the live state and the other conversations",
            state.contains("Queue:")
                && state.contains("Loop:")
                && read("status.md") == state
                && read("conversations/2026-01-01-x.md").contains("hi there")
                && !folder.join(brief::FOLDER).join("conversations/project.md").exists(),
        );
        let _ = std::fs::remove_dir_all(&folder);
    }
    let scope_safe = window
        .update(cx, |s, _, cx| {
            s.set_scope(None, None, cx);
            s.open_fork("atlas-api", "quota", cx);
            s.confirm_discard = true;
            s.dock_full = true;
            s.picked.push(("atlas-api".into(), "old".into()));
            s.set_scope(Some("ledger".into()), None, cx);
            !s.dock_full && !s.confirm_discard && s.picked.is_empty() && s.landing.as_ref().is_none_or(|l| l.project() == "ledger")
        })
        .unwrap_or(false);
    check("changing projects clears stale task selections and fork confirmations", scope_safe);
    let panels = window
        .update(cx, |s, _, cx| {
            s.open_record("atlas-api", "previous", cx);
            s.open_blocked("orbit-web", "example.invalid", None, cx);
            let blocked = s.record.is_none() && s.blocked.is_some();
            s.open_approval("atlas-api", cx);
            let approval = s.blocked.is_none() && s.approval.is_some() && s.record.is_none();
            s.open_record("atlas-api", "previous", cx);
            s.open_fork("atlas-api", "quota", cx);
            blocked && approval && s.approval.is_none() && s.record.is_none()
        })
        .unwrap_or(false);
    check("network panels release the previous record or decision", panels);
    let _ = window.update(cx, |s, window, cx| {
        s.go(Page::Tasks, cx);
        s.set_scope(Some("ledger".into()), None, cx);
        s.start_task(window, cx);
        s.choose_destination("ledger", None, Some("billing/.agent/tasks"), cx);
        s.create_inputs[0].update(cx, |i, cx| i.set_text("Billing follow-up", cx));
        s.label_input.update(cx, |i, cx| i.set_text("billing", cx));
        s.open_task_titled("Document the retry", cx);
        s.set_scope(Some("atlas-api".into()), None, cx);
    });
    send(cx, vec![]);
    let fresh = window
        .update(cx, |s, window, cx| {
            s.start_task(window, cx);
            let empty = s.create_inputs[0].read(cx).text().is_empty() && s.create_project.as_deref() == Some("atlas-api");
            s.cancel_task(cx);
            s.open_task_titled("Document the retry", cx);
            empty
        })
        .unwrap_or(false);
    send(cx, vec![]);
    // The draft is a card in ledger's Todo column; a click on it opens the form again.
    let carded = window
        .update(cx, |s, window, cx| {
            s.set_scope(Some("ledger".into()), None, cx);
            let card = s.draft_cards(cx).into_iter().find(|d| d.title == "Billing follow-up" && d.project.as_deref() == Some("ledger"));
            card.map(|d| s.resume_task(d.at, window, cx)).is_some()
        })
        .unwrap_or(false);
    send(cx, vec![]);
    snap(cx, "resume-draft");
    let resumed = carded
        && window
        .update(cx, |s, _, cx| {
            if !s.creating || s.label_input.read(cx).text() != "billing" {
                return false;
            }
            s.create_backlog = true;
            s.create_task(cx);
            let shared = s.shared().clone();
            let w = shared.world.lock().unwrap();
            w.project("ledger").is_some_and(|p| {
                p.backlog
                    .iter()
                    .any(|t| t.title == "Billing follow-up" && t.more.queue == "billing/.agent/tasks" && t.more.labels == ["billing"])
            })
        })
        .unwrap_or(false);
    check("a hidden draft retains its label, project and queue across a project change", fresh && resumed);
    // Task drafts are written with the other drafts and read back after a restart.
    let kept = window
        .update(cx, |s, window, cx| {
            s.start_task(window, cx);
            s.create_inputs[0].update(cx, |i, cx| i.set_text("Kept over a restart", cx));
            s.create_subtasks = vec!["One step".into()];
            s.create_priority = "high";
            let text = s.drafts_text(cx);
            s.discard_create(cx);
            let before = s.draft_cards(cx).len();
            s.read_drafts(&text);
            let cards = s.draft_cards(cx);
            let back = cards.iter().find(|d| d.title == "Kept over a restart").is_some_and(|d| d.subtasks == 1 && d.priority == "high");
            if let Some(at) = cards.iter().find(|d| d.title == "Kept over a restart").map(|d| d.at) {
                s.discard_draft(at, cx);
            }
            back && cards.len() == before + 1
        })
        .unwrap_or(false);
    check("a task draft is written with the other drafts and comes back after a restart", kept);
    // Past five destinations the form offers its subprojects in a filtered menu: Tab from the filter
    // passes an unavailable one, and the pick files the task there and keeps the draft. Up to five
    // stay chips: Shift-Tab from the title reaches the last one, and Return picks it.
    let ledger_queues = window
        .update(cx, |s, _, _| s.shared().world.lock().ok().and_then(|w| w.project("ledger").map(|p| p.queues.clone())))
        .ok()
        .flatten()
        .unwrap_or_default();
    let prod = "terraform/environments/va1/immersive-apps-prod/.agent/tasks";
    let open_form = |cx: &mut gpui::AsyncApp, n: usize| {
        let _ = window.update(cx, |s, window, cx| {
            let paths = ["gcp/blitz", "gcp/immersiveai", "va1/immersive-apps-dev", "va1/immersive-apps-prod", "va1", "va1/blitz-apps"];
            let queues: Vec<(String, bool)> = std::iter::once(".agent/tasks".to_string())
                .chain(paths.iter().map(|q| format!("terraform/environments/{q}/.agent/tasks")))
                .map(|q| (q.clone(), !q.contains("apps-dev")))
                .take(n)
                .collect();
            s.shared().update(|w| w.projects.iter_mut().filter(|p| p.name == "ledger").for_each(|p| p.queues = queues.clone()));
            s.shut_run_menu(cx);
            s.set_scope(Some("ledger".into()), None, cx);
            s.start_task(window, cx);
            s.choose_destination("ledger", None, Some(".agent/tasks"), cx);
            s.create_inputs[0].update(cx, |i, cx| i.set_text("Rotate the prod keys", cx));
            window.focus(&gpui::Focusable::focus_handle(s.create_inputs[0].read(cx), cx), cx);
        });
        send(cx, vec![]);
    };
    let destination = |cx: &mut gpui::AsyncApp| {
        window.update(cx, |s, _, _| s.create_destination.as_ref().map(|(_, q)| q.clone())).ok().flatten().unwrap_or_default()
    };
    open_form(cx, 5);
    key(cx, "shift-tab");
    send(cx, vec![]);
    key(cx, "enter");
    send(cx, vec![]);
    let chips = destination(cx) == prod && window.update(cx, |s, _, _| s.run_menu.is_none()).unwrap_or(false);
    let _ = window.update(cx, |s, _, cx| s.discard_create(cx));
    open_form(cx, 7);
    let _ = window.update(cx, |s, window, cx| {
        s.toggle_filter_menu("create-queue", window, cx);
        s.menu_filter.update(cx, |i, cx| i.set_text("APPS", cx));
    });
    send(cx, vec![]);
    key(cx, "tab");
    send(cx, vec![]);
    let menu = window
        .update(cx, |_, window, cx| ui::trap_focus(ui::Trap::Menu).is_some_and(|inside| inside.contains_focused(window, cx)))
        .unwrap_or(false);
    key(cx, "enter");
    send(cx, vec![]);
    let filed = window
        .update(cx, |s, window, cx| {
            let picked = s.run_menu.is_none()
                && s.create_destination.as_ref().is_some_and(|(_, q)| q == prod)
                && gpui::Focusable::focus_handle(s.create_inputs[0].read(cx), cx).is_focused(window)
                && s.create_inputs[0].read(cx).text() == "Rotate the prod keys";
            s.create_backlog = true;
            s.create_task(cx);
            let shared = s.shared().clone();
            let landed = {
                let mut w = shared.world.lock().unwrap();
                let filed = |t: &model::Task| t.title == "Rotate the prod keys" && t.more.queue == prod;
                let landed = w.project("ledger").is_some_and(|p| p.backlog.iter().any(filed));
                if let Some(p) = w.projects.iter_mut().find(|p| p.name == "ledger") {
                    p.queues = ledger_queues.clone();
                    p.backlog.retain(|t| !filed(t));
                }
                landed
            };
            s.set_scope(None, None, cx);
            picked && landed
        })
        .unwrap_or(false);
    check("five subprojects stay chips; past five a filtered menu skips an unavailable one and files there", chips && menu && filed);
    // The form's main button follows what is written: it investigates until all three are.
    let follows = window
        .update(cx, |s, window, cx| {
            s.set_scope(Some("atlas-api".into()), None, cx);
            s.start_task(window, cx);
            s.create_inputs[0].update(cx, |i, cx| i.set_text("Investigated for the queue", cx));
            let bare = s.investigates_by_default(cx);
            s.create_inputs[1].update(cx, |i, cx| i.set_text("Written by hand.", cx));
            let partly = s.investigates_by_default(cx);
            for at in 2..4 {
                s.create_inputs[at].update(cx, |i, cx| i.set_text("Written by hand.", cx));
            }
            let written = !s.investigates_by_default(cx);
            for at in 1..4 {
                s.create_inputs[at].update(cx, |i, cx| i.set_text("", cx));
            }
            bare && partly && written
        })
        .unwrap_or(false);
    check("the form investigates a task until its context, acceptance and approach are written", follows);
    // What the board holds for a task of atlas-api, by its title: in the queue, in the backlog,
    // its card in Todo, and what that card says.
    let stands = |s: &ui::Shell, title: &str| -> (bool, bool, bool, Option<ui::Investigating>) {
        let shared = s.shared().clone();
        let w = shared.world.lock().unwrap();
        let Some(p) = w.project("atlas-api") else { return (false, false, false, None) };
        let queued = p.tasks.iter().any(|t| t.title == title);
        match p.backlog.iter().find(|t| t.title == title) {
            Some(t) => (queued, true, s.held_for_todo("atlas-api", t), s.investigating("atlas-api", t)),
            None => (queued, false, false, None),
        }
    };
    let id_of = |s: &ui::Shell, title: &str| -> String {
        let shared = s.shared().clone();
        let w = shared.world.lock().unwrap();
        let task = w.project("atlas-api").and_then(|p| p.tasks.iter().chain(p.backlog.iter()).find(|t| t.title == title));
        task.map(|t| t.id.clone()).unwrap_or_default()
    };
    // The simulated agent's reply to an investigation, written here so nothing waits for it.
    let reply = |s: &mut ui::Shell, title: &str, text: &str| {
        let id = id_of(s, title);
        if let Some(thread) = s.threads.get(&("atlas-api".to_string(), id.clone())) {
            thread.push(acp::Item::Agent(text.replace("<id>", &id)));
        }
    };
    // What the person writes back in that conversation. Only replies after it count.
    let says = |s: &mut ui::Shell, title: &str, text: &str| {
        if let Some(thread) = s.threads.get(&("atlas-api".to_string(), id_of(s, title))) {
            thread.push(acp::Item::You(text.to_string()));
        }
    };
    let investigated = window
        .update(cx, |s, _, cx| {
            s.create_and_investigate(cx);
            let filed = stands(s, "Investigated for the queue") == (false, true, true, Some(ui::Investigating::Waits));
            s.sync_investigations(cx);
            let runs = stands(s, "Investigated for the queue") == (false, true, true, Some(ui::Investigating::Runs));
            // An offer to move another task moves nothing.
            reply(s, "Investigated for the queue", "Done.\n\n```actions\npromote 2026-01-01-another-task\n```");
            s.sync_investigations(cx);
            let other = stands(s, "Investigated for the queue") == (false, true, true, Some(ui::Investigating::NeedsYou));
            // A question keeps it in the backlog, even beside an offer.
            says(s, "Investigated for the queue", "That is another task.");
            reply(s, "Investigated for the queue", "```ask\nWhich store?\n- Postgres\n- Redis\n```\n```actions\npromote <id>\n```");
            s.sync_investigations(cx);
            let asks = stands(s, "Investigated for the queue") == (false, true, true, Some(ui::Investigating::NeedsYou));
            // Answered, the agent offers the move alone, and the task goes to todo.
            says(s, "Investigated for the queue", "Postgres.");
            s.sync_investigations(cx);
            let waits = stands(s, "Investigated for the queue") == (false, true, true, Some(ui::Investigating::NeedsYou));
            reply(s, "Investigated for the queue", "Described.\n\n```actions\npromote <id>\n```");
            s.sync_investigations(cx);
            let moved = stands(s, "Investigated for the queue") == (true, false, false, None) && s.investigations.is_empty();
            filed && runs && other && asks && waits && moved
        })
        .unwrap_or(false);
    check("an investigated task waits in the backlog with its card in Todo, and moves once its agent offers it and asks nothing", investigated);
    // A task's conversation keeps its agent across a move, so the agent is told the new folder once.
    let told = window
        .update(cx, |s, _, _| {
            let key = ("atlas-api".to_string(), "told-check".to_string());
            let brief = "Task id: told-check\nTask folder: .agent/tasks/xx_backlog/told-check\n\nRead its task.md first.";
            let still = s.moved_line(&key, brief, ".agent/tasks/xx_backlog/told-check").is_none();
            let line = s.moved_line(&key, brief, ".agent/tasks/00_todo/told-check");
            let once = s.moved_line(&key, brief, ".agent/tasks/00_todo/told-check").is_none();
            let again = s.moved_line(&key, brief, ".agent/tasks/10_in_progress/told-check");
            s.told_folder.remove(&key);
            still
                && line.is_some_and(|l| l.contains(".agent/tasks/00_todo/told-check") && !l.contains('\n'))
                && once
                && again.is_some_and(|l| l.contains(".agent/tasks/10_in_progress/told-check"))
        })
        .unwrap_or(false);
    check("a task conversation's agent is told its task's new folder once per move, and not when it stayed", told);
    // coop files no half-written task. With an investigation the agent gets what is written.
    let noted = window
        .update(cx, |s, window, cx| {
            let title = "Investigated with a note";
            s.start_task(window, cx);
            s.create_inputs[0].update(cx, |i, cx| i.set_text(title, cx));
            s.create_inputs[1].update(cx, |i, cx| i.set_text("Uploads fail on slow links.", cx));
            s.create_subtasks.push("Reproduce it".into());
            s.create_task(cx);
            let refused = s.creating && stands(s, title) == (false, false, false, None);
            s.create_and_investigate(cx);
            let filed = stands(s, title) == (false, true, true, Some(ui::Investigating::Waits));
            let notes = s.investigations.last().map(|i| i.notes.clone()).unwrap_or_default();
            let kept = notes == "**Context:** Uploads fail on slow links.\n\n**Subtasks:**\n- Reproduce it";
            // The notes are written with the investigation, for one that starts after a restart.
            let text = s.drafts_text(cx);
            s.investigations.clear();
            s.read_drafts(&text);
            let back = s.investigations.last().is_some_and(|i| i.notes == notes);
            s.sync_investigations(cx);
            let first = s.threads.get(&("atlas-api".to_string(), id_of(s, title))).and_then(|t| t.items().first().cloned());
            let shown = matches!(first, Some(acp::Item::Coop(line)) if line.ends_with(&format!("You wrote:\n\n{notes}")));
            reply(s, title, "Described.\n\n```actions\npromote <id>\n```");
            s.sync_investigations(cx);
            refused && filed && kept && back && shown && stands(s, title).0 && s.investigations.is_empty()
        })
        .unwrap_or(false);
    check("a form with part of the description is refused as it is and goes to an investigating agent with what is written", noted);
    // Two run at once. The third starts when one of them ends.
    let limited = window
        .update(cx, |s, window, cx| {
            let titles = ["Investigated first", "Investigated second", "Investigated third"];
            for title in titles {
                s.start_task(window, cx);
                s.create_inputs[0].update(cx, |i, cx| i.set_text(title, cx));
                s.create_and_investigate(cx);
            }
            s.sync_investigations(cx);
            let marks: Vec<_> = titles.iter().map(|t| stands(s, t).3).collect();
            let two = marks == [Some(ui::Investigating::Runs), Some(ui::Investigating::Runs), Some(ui::Investigating::Waits)];
            reply(s, "Investigated first", "Described.\n\n```actions\npromote <id>\n```");
            s.sync_investigations(cx);
            s.sync_investigations(cx);
            let next = stands(s, "Investigated first").0 && stands(s, "Investigated third").3 == Some(ui::Investigating::Runs);
            // A card dropped on the backlog stays there: nothing moves it to todo.
            let second = id_of(s, "Investigated second");
            s.drop_card("atlas-api", &second, true, cx);
            let kept = stands(s, "Investigated second") == (false, true, false, Some(ui::Investigating::Runs));
            reply(s, "Investigated second", "Described.\n\n```actions\npromote <id>\n```");
            s.sync_investigations(cx);
            let stayed = stands(s, "Investigated second") == (false, true, false, None);
            // What is left is written with the drafts. After a restart no conversation is
            // open, and an agent that had not answered is asked again.
            let text = s.drafts_text(cx);
            let before = s.investigations.clone();
            s.investigations.clear();
            s.threads.remove(&("atlas-api".to_string(), id_of(s, "Investigated third")));
            s.read_drafts(&text);
            s.read_drafts(&text);
            let back = before.len() == 1
                && s.investigations.len() == 1
                && s.investigations[0].path == before[0].path
                && s.investigations[0].to_queue
                && stands(s, "Investigated third").3 == Some(ui::Investigating::Waits);
            s.sync_investigations(cx);
            let again = stands(s, "Investigated third").3 == Some(ui::Investigating::Runs);
            reply(s, "Investigated third", "Described.\n\n```actions\npromote <id>\n```");
            s.sync_investigations(cx);
            let ended = stands(s, "Investigated third").0 && s.investigations.is_empty();
            two && next && kept && stayed && back && again && ended
        })
        .unwrap_or(false);
    check("two investigations run at once, a card dropped on the backlog stays there, and one not answered yet is kept over a restart", limited);
    // An agent that could not start leaves the card waiting for the person, for a queue task
    // and for an idea alike, and several cards sent to the backlog take a held one along.
    let stopped = window
        .update(cx, |s, window, cx| {
            let titles = ["Investigation that could not start", "Idea that could not start"];
            for (at, title) in titles.iter().enumerate() {
                s.start_task(window, cx);
                s.create_inputs[0].update(cx, |i, cx| i.set_text(*title, cx));
                s.create_backlog = at == 1;
                s.create_and_investigate(cx);
            }
            s.sync_investigations(cx);
            for title in titles {
                let key = ("atlas-api".to_string(), id_of(s, title));
                let said = s.threads.get(&key).map(|t| t.items().to_vec()).unwrap_or_default();
                s.threads.insert(key, acp::Thread::shown(said, acp::State::Failed("The container runtime is not running.".into())));
            }
            s.sync_investigations(cx);
            s.sync_investigations(cx);
            let waits = stands(s, titles[0]) == (false, true, true, Some(ui::Investigating::NeedsYou))
                && stands(s, titles[1]) == (false, true, false, Some(ui::Investigating::NeedsYou));
            // Picked with another card and sent to the backlog, the held one stays there.
            s.picked = vec![("atlas-api".to_string(), id_of(s, titles[0])), ("atlas-api".to_string(), id_of(s, titles[1]))];
            s.move_picked(true, cx);
            let kept = stands(s, titles[0]) == (false, true, false, Some(ui::Investigating::NeedsYou));
            // Picked and sent to todo, a held card is not taken from its agent.
            s.start_task(window, cx);
            s.create_inputs[0].update(cx, |i, cx| i.set_text("Held while others move", cx));
            s.create_and_investigate(cx);
            s.sync_investigations(cx);
            s.picked = vec![("atlas-api".to_string(), id_of(s, "Held while others move")), ("atlas-api".to_string(), id_of(s, titles[1]))];
            s.move_picked(false, cx);
            let held = stands(s, "Held while others move") == (false, true, true, Some(ui::Investigating::Runs)) && stands(s, titles[1]).0;
            // The agent answers at last, and each ends as it would have.
            reply(s, titles[0], "Described.\n\n```actions\npromote <id>\n```");
            reply(s, "Held while others move", "Described.\n\n```actions\npromote <id>\n```");
            s.sync_investigations(cx);
            s.sync_investigations(cx);
            let ended = stands(s, titles[0]) == (false, true, false, None) && stands(s, "Held while others move").0;
            // The idea moved by hand is dropped once it has been out of the backlog for a minute.
            let left = s.investigations.len() == 1 && s.investigations[0].path.ends_with(&id_of(s, titles[1]));
            s.investigations.clear();
            waits && kept && held && ended && left
        })
        .unwrap_or(false);
    check("an agent that could not start leaves the card waiting, and cards moved together leave a held one with its agent", stopped);
    // Another queue's task with the same id renames this one on the board. Its conversation
    // follows, and a card whose agent asked a question ends its wait when dropped on the backlog.
    let renamed = window
        .update(cx, |s, window, cx| {
            let title = "Renamed while investigated";
            s.start_task(window, cx);
            s.create_inputs[0].update(cx, |i, cx| i.set_text(title, cx));
            s.create_and_investigate(cx);
            s.sync_investigations(cx);
            let old = id_of(s, title);
            let new = format!("billing/.agent/tasks/{old}");
            s.demo.update(|w| {
                let ideas = w.projects.iter_mut().find(|p| p.name == "atlas-api").map(|p| &mut p.backlog);
                if let Some(t) = ideas.and_then(|l| l.iter_mut().find(|t| t.id == old)) {
                    t.id = new.clone();
                }
            });
            s.sync_investigations(cx);
            let kept = |s: &ui::Shell, id: &str| s.threads.contains_key(&("atlas-api".to_string(), id.to_string()));
            let followed = kept(s, &new) && !kept(s, &old) && stands(s, title) == (false, true, true, Some(ui::Investigating::Runs));
            reply(s, title, "```ask\nWhich store?\n```");
            s.sync_investigations(cx);
            let asks = stands(s, title) == (false, true, true, Some(ui::Investigating::NeedsYou));
            s.drop_card("atlas-api", &new, true, cx);
            followed && asks && stands(s, title) == (false, true, false, None) && s.investigations.is_empty()
        })
        .unwrap_or(false);
    check("a renamed task keeps its conversation, and one whose agent asked ends its wait when dropped on the backlog", renamed);
    // Saved to the backlog, it is described there and nothing moves it.
    let idea = window
        .update(cx, |s, window, cx| {
            s.start_task(window, cx);
            s.create_inputs[0].update(cx, |i, cx| i.set_text("Investigated as an idea", cx));
            s.create_backlog = true;
            s.create_and_investigate(cx);
            s.sync_investigations(cx);
            let runs = stands(s, "Investigated as an idea") == (false, true, false, Some(ui::Investigating::Runs));
            reply(s, "Investigated as an idea", "Described.\n\n```actions\npromote <id>\n```");
            s.sync_investigations(cx);
            runs && stands(s, "Investigated as an idea") == (false, true, false, None) && s.investigations.is_empty()
        })
        .unwrap_or(false);
    check("an idea saved with an investigation is described in the backlog and stays there", idea);
    // Tab in the subtask field adds what is typed and stays there for the next one; an empty field moves on.
    let _ = window.update(cx, |s, window, cx| {
        s.start_task(window, cx);
        s.subtask_input.update(cx, |i, cx| i.set_text("First step", cx));
        let focus = gpui::Focusable::focus_handle(s.subtask_input.read(cx), cx);
        window.focus(&focus, cx);
    });
    send(cx, vec![]);
    key(cx, "tab");
    let stayed = window
        .update(cx, |s, window, cx| {
            let added = s.create_subtasks == ["First step"] && s.subtask_input.read(cx).text().is_empty();
            added && gpui::Focusable::focus_handle(s.subtask_input.read(cx), cx).is_focused(window)
        })
        .unwrap_or(false);
    key(cx, "tab");
    let moved = window
        .update(cx, |s, window, cx| {
            let gone = !gpui::Focusable::focus_handle(s.subtask_input.read(cx), cx).is_focused(window) && s.create_subtasks.len() == 1;
            s.discard_create(cx);
            gone
        })
        .unwrap_or(false);
    check("Tab adds a typed subtask and stays in the field; Tab on an empty field moves on", stayed && moved);
    // A draft's × on its card discards it.
    let _ = window.update(cx, |s, window, cx| {
        s.go(Page::Tasks, cx);
        s.set_scope(None, None, cx);
        s.start_task(window, cx);
        s.create_inputs[0].update(cx, |i, cx| i.set_text("Throwaway draft", cx));
        s.hide_create(cx);
    });
    send(cx, vec![]);
    snap(cx, "draft-card");
    let drafted = window.update(cx, |s, _, cx| s.draft_cards(cx).iter().any(|d| d.title == "Throwaway draft")).unwrap_or(false);
    click(cx, 518., 206.);
    send(cx, vec![]);
    let gone = window.update(cx, |s, _, cx| !s.draft_cards(cx).iter().any(|d| d.title == "Throwaway draft")).unwrap_or(false);
    check("the × on a draft's card discards that draft", drafted && gone);

    // Review: an unpushed commit sits under its branch row, and the row's arrow folds them.
    let _ = window.update(cx, |s, _, cx| {
        s.set_scope(None, None, cx);
        s.go(Page::Review, cx);
    });
    send(cx, vec![]);
    snap(cx, "review-unpushed");
    // The list starts under its search field.
    click(cx, 428., 454.);
    send(cx, vec![]);
    let opened = window
        .update(cx, |s, _, _| {
            matches!(&s.landing, Some(ui::Landing::Commit { project, .. }) if project == "atlas-api") && s.commit_from.as_deref() == Some("atlas-api")
        })
        .unwrap_or(false);
    click(cx, 290., 406.);
    send(cx, vec![]);
    let folded = window.update(cx, |s, _, _| s.branch_rows.get("atlas-api") == Some(&0)).unwrap_or(false);
    click(cx, 290., 406.);
    send(cx, vec![]);
    let shown = window.update(cx, |s, _, _| !s.branch_rows.contains_key("atlas-api")).unwrap_or(false);
    check("an unpushed commit opens from under its branch row, and the row's arrow folds and shows them", opened && folded && shown);

    // The diff by keyboard: the arrows move a line and Return opens a comment on it.
    let _ = window.update(cx, |s, window, cx| {
        s.tab = ui::Tab::Files;
        window.focus(&s.diff_focus, cx);
        cx.notify();
    });
    send(cx, vec![]);
    key(cx, "down");
    key(cx, "down");
    send(cx, vec![]);
    let moved = window.update(cx, |s, _, _| s.line_at.get().is_some() && s.composing.is_none()).unwrap_or(false);
    key(cx, "enter");
    send(cx, vec![]);
    snap(cx, "diff-keyboard");
    let commented = window
        .update(cx, |s, _, cx| {
            let on = s.composing.is_some() && s.composing == s.line_at.get();
            s.cancel_comment(cx);
            on
        })
        .unwrap_or(false);
    check("in a focused diff the arrows move a line and Return opens a comment on it", moved && commented);

    // The automatic review reads a commit as it reads a fork.
    let found = window
        .update(cx, |s, _, cx| {
            let before = s.open_comments().len();
            s.first_read(cx);
            matches!(s.landing, Some(ui::Landing::Commit { .. })) && s.open_comments().len() > before
        })
        .unwrap_or(false);
    check("the automatic review leaves its findings on a commit's lines", found);

    // cmd-k opens the quick switcher: typing narrows it, Down reaches a row, and Return opens it.
    let write = |cx: &mut gpui::AsyncApp, text: &str| {
        for c in text.chars() {
            let _ = cx.update_window(any, |_, window, cx| {
                let stroke = Keystroke { modifiers: Modifiers::default(), key: c.to_string(), key_char: Some(c.to_string()) };
                window.dispatch_keystroke(stroke, cx);
            });
        }
        send(cx, vec![]);
    };
    let _ = window.update(cx, |s, _, cx| {
        s.set_scope(None, None, cx);
        s.go(Page::Overview, cx);
    });
    send(cx, vec![]);
    key(cx, "cmd-k");
    let open = window
        .update(cx, |s, window, cx| {
            s.run_menu == Some(views::switcher::MENU) && gpui::Focusable::focus_handle(s.menu_filter.read(cx), cx).is_focused(window)
        })
        .unwrap_or(false);
    write(cx, "csv-exp");
    snap(cx, "switcher");
    key(cx, "down");
    let on_row = window
        .update(cx, |s, window, cx| {
            !gpui::Focusable::focus_handle(s.menu_filter.read(cx), cx).is_focused(window)
                && ui::trap_focus(ui::Trap::Menu).is_some_and(|inside| inside.contains_focused(window, cx))
        })
        .unwrap_or(false);
    key(cx, "enter");
    send(cx, vec![]);
    let forked = window
        .update(cx, |s, _, _| {
            s.run_menu.is_none()
                && s.page == Page::Review
                && s.landing == Some(ui::Landing::Fork { project: "ledger".into(), name: "csv-export".into() })
        })
        .unwrap_or(false);
    check("cmd-k opens the switcher; typing, Down and Return open the fork it found", open && on_row && forked);
    // Down past the rows in view scrolls the focused one into view under the filter field.
    key(cx, "cmd-k");
    for _ in 0..20 {
        key(cx, "down");
    }
    send(cx, vec![]);
    let scrolled = window
        .update(cx, |s, _, _| (s.switch_rows.borrow().1, f32::from(s.scroll("switch-rows").handle.offset().y)))
        .unwrap_or((None, 0.0));
    key(cx, "escape");
    send(cx, vec![]);
    check("Down through the switcher scrolls the focused row into view", scrolled.0 == Some(19) && scrolled.1 < 0.0);
    // Among thousands of finished tasks, Return in the filter opens the one typed.
    let _ = window.update(cx, |s, _, _| {
        s.shared().update(|w| {
            let Some(p) = w.projects.iter_mut().find(|p| p.name == "ledger") else { return };
            let Some(base) = p.tasks.first().cloned() else { return };
            p.tasks.extend((0..3000).map(|i| model::Task {
                id: format!("2025-01-01-bulk-{i}"),
                title: format!("Bulk task {i}"),
                state: model::TaskState::Done,
                ..base.clone()
            }));
        })
    });
    send(cx, vec![]);
    key(cx, "cmd-k");
    write(cx, "bulk task 2999");
    let drawn = window
        .update(cx, |s, _, cx| {
            let typed = s.menu_filter.read(cx).text().to_string();
            let find = |typed: &str| s.switcher.borrow().as_ref().map(|i| (i.entries.len(), views::switcher::find(&i.entries, typed)));
            find(&typed).zip(find("")).map(|((all, found), (_, page))| (all, found.1, page.0.len()))
        })
        .ok()
        .flatten();
    key(cx, "enter");
    send(cx, vec![]);
    let opened = window.update(cx, |s, _, _| s.task.clone()).ok().flatten();
    check(
        "the switcher over 3000 more tasks draws one page and Return opens the one typed",
        drawn.is_some_and(|(all, found, page)| all > 3000 && found == 1 && page == views::switcher::SHOWN)
            && opened == Some(("ledger".into(), "2025-01-01-bulk-2999".into())),
    );
    let _ = window.update(cx, |s, _, cx| {
        s.close_task(cx);
        s.shared().update(|w| {
            if let Some(p) = w.projects.iter_mut().find(|p| p.name == "ledger") {
                p.tasks.retain(|t| !t.id.starts_with("2025-01-01-bulk-"));
            }
        });
    });
    send(cx, vec![]);

    // Tab stays inside an open menu and reaches its rows.
    let _ = window.update(cx, |s, _, cx| {
        s.open_branch("atlas-api", cx);
        s.toggle_run_menu("push", "", cx);
    });
    send(cx, vec![]);
    key(cx, "tab");
    send(cx, vec![]);
    let in_menu = window
        .update(cx, |s, window, cx| {
            s.run_menu == Some("push") && ui::trap_focus(ui::Trap::Menu).is_some_and(|inside| inside.contains_focused(window, cx))
        })
        .unwrap_or(false);
    key(cx, "escape");
    send(cx, vec![]);
    check("Tab moves into an open menu's rows and keeps it open", in_menu);

    // The automatic review's card: Tab walks its controls, and leaves it open.
    let _ = window.update(cx, |s, _, cx| {
        s.open_fork("ledger", "csv-export", cx);
        s.tab = ui::Tab::Files;
        cx.notify();
    });
    send(cx, vec![]);
    let _ = window.update(cx, |s, window, cx| {
        s.auto_review_open = true;
        let field = gpui::Focusable::focus_handle(s.review_ask.read(cx), cx);
        window.focus(&field, cx);
        cx.notify();
    });
    send(cx, vec![]);
    key(cx, "tab");
    send(cx, vec![]);
    let in_card = window
        .update(cx, |s, window, cx| {
            let field = gpui::Focusable::focus_handle(s.review_ask.read(cx), cx);
            let kept = s.auto_review_open && !field.is_focused(window) && ui::trap_focus(ui::Trap::Card).is_some_and(|inside| inside.contains_focused(window, cx));
            s.auto_review_open = false;
            cx.notify();
            kept
        })
        .unwrap_or(false);
    check("Tab in the automatic review's card moves to its next control and keeps the card open", in_card);

    // A saved subtask is rewritten in its row, and a focused field lights its frame.
    let _ = window.update(cx, |s, window, cx| {
        s.go(Page::Tasks, cx);
        s.start_task(window, cx);
        s.create_subtasks = vec!["first".into(), "second".into()];
        s.edit_subtask(0, window, cx);
    });
    send(cx, vec![]);
    let lit = window.update(cx, |s, _, _| input::lit(&s.subtask_edit)).unwrap_or(false);
    let _ = window.update(cx, |s, _, cx| s.subtask_edit.update(cx, |i, cx| i.set_text("rewritten", cx)));
    key(cx, "enter");
    send(cx, vec![]);
    let saved = window
        .update(cx, |s, window, cx| {
            let ok = s.create_subtasks == vec!["rewritten".to_string(), "second".to_string()]
                && s.subtask_editing.is_none()
                && gpui::Focusable::focus_handle(s.subtask_input.read(cx), cx).is_focused(window);
            s.edit_subtask(1, window, cx);
            s.subtask_edit.update(cx, |i, cx| i.set_text("", cx));
            ok
        })
        .unwrap_or(false);
    send(cx, vec![]);
    let dropped = window
        .update(cx, |s, _, cx| {
            s.end_subtask_edit(cx);
            let dropped = s.create_subtasks == vec!["rewritten".to_string()];
            s.discard_create(cx);
            dropped
        })
        .unwrap_or(false);
    let saved = saved && dropped;
    check("a saved subtask is rewritten in its row, Return keeps it, and one left empty is removed", lit && saved);

    // Blocked activity: coop's setup checks come in on the chip, and rule creation starts in the host detail.
    let _ = window.update(cx, |s, _, cx| {
        s.go(Page::Network, cx);
        s.open_activity(true, false, cx);
    });
    send(cx, vec![]);
    snap(cx, "blocked-activity");
    let setup = |cx: &mut gpui::AsyncApp| window.update(cx, |s, _, _| s.activity.setup).unwrap_or(false);
    let hidden = !setup(cx);
    click(cx, 358., 87.);
    send(cx, vec![]);
    let shown = setup(cx);
    click(cx, 358., 87.);
    send(cx, vec![]);
    check("coop's setup checks are hidden until their chip is pressed", hidden && shown && !setup(cx));
    click(cx, 585., 334.);
    send(cx, vec![]);
    check(
        "a blocked destination shows its attempts first",
        window.update(cx, |s, _, _| s.showing_activity() && !s.activity.view.hosts && s.blocked.is_none()).unwrap_or(false),
    );
    click(cx, 1347., 232.);
    send(cx, vec![]);
    let allowed = window.update(cx, |s, _, _| s.blocked.as_ref().is_some_and(|(_, host)| host == "registry.yarnpkg.com") && !s.activity.open).unwrap_or(false);
    check("Create rule opens the selected host's fix", allowed);
    click(cx, 1360., 861.);
    send(cx, vec![]);
    check("adding a rule opens access review", window.update(cx, |s, _, _| s.approval.is_some() && s.blocked.is_none()).unwrap_or(false));

    // The first launch, from a plan saved from a real project. Each stage's main button names
    // the first thing still missing.
    let stage = |cx: &mut gpui::AsyncApp, name: &'static str| {
        window
            .update(cx, |s, _, cx| {
                s.stage_setup(name, cx);
                let shared = s.shared().clone();
                let w = shared.world.lock().unwrap_or_else(|e| e.into_inner());
                (s.welcome(&w), s.bare(&w), s.setup.as_ref().map(|setup| setup.step(&w)))
            })
            .unwrap_or((false, false, None))
    };
    // A project that kept its own AGENTS.md gets the offer to add Coop's instructions, and the
    // change is among the files to read once the person asked for it.
    let offer = |cx: &mut gpui::AsyncApp| {
        window
            .update(cx, |s, _, _| {
                let setup = s.setup.as_ref()?;
                let plan = setup.plan.as_ref()?;
                let change = plan.files().any(|c| c.path == "AGENTS.md" && c.changes);
                Some((plan.instructions.as_ref()?.available, setup.choices.add_instructions, change, setup.open_file.clone()))
            })
            .ok()
            .flatten()
    };
    stage(cx, "instructions");
    let offered = offer(cx);
    stage(cx, "instructions-added");
    let asked = offer(cx);
    send(cx, vec![]);
    snap(cx, "setup-instructions-added");
    check(
        "a kept AGENTS.md gets the offer of Coop's instructions, and the change shows once asked for",
        offered == Some((true, false, false, Some(".agent/claude/hooks/commit-gate.sh".into())))
            && asked == Some((true, true, true, Some("AGENTS.md".into()))),
    );
    // Preview changes shows the change and chooses nothing: Cancel leaves the files to write as
    // they were, and only Accept adds AGENTS.md to them.
    let previewed = |cx: &mut gpui::AsyncApp| {
        window
            .update(cx, |s, _, _| {
                let setup = s.setup.as_ref()?;
                let change = setup.plan.as_ref()?.files().any(|c| c.path == "AGENTS.md");
                Some((setup.choices.add_instructions, change, setup.instructions_preview.is_some()))
            })
            .ok()
            .flatten()
    };
    stage(cx, "instructions-preview");
    let open = previewed(cx);
    send(cx, vec![]);
    snap(cx, "setup-instructions-preview");
    let _ = window.update(cx, |s, _, cx| s.setup_close_instructions(cx));
    let cancelled = previewed(cx);
    stage(cx, "instructions-preview");
    let _ = window.update(cx, |s, _, cx| s.setup_accept_instructions(cx));
    let accepted = previewed(cx);
    let step = window.update(cx, |s, _, _| {
        let shared = s.shared().clone();
        let w = shared.world.lock().unwrap_or_else(|e| e.into_inner());
        s.setup.as_ref().map(|setup| setup.step(&w))
    });
    check(
        "a preview of AGENTS.md chooses nothing, Cancel keeps the files to write, and Accept adds the change",
        open == Some((false, false, true))
            && cancelled == Some((false, false, false))
            && accepted == Some((true, true, false))
            && step.ok().flatten() == Some(onboard::Step::Write),
    );
    // Commit .tool-versions shows the file first; Cancel closes it with nothing committed.
    let shown = |cx: &mut gpui::AsyncApp| {
        window
            .update(cx, |s, _, _| s.setup.as_ref().map(|s| (s.tool_versions_preview.is_some(), s.committing_tool_versions)))
            .ok()
            .flatten()
    };
    stage(cx, "tool-versions");
    let offered = window
        .update(cx, |s, _, _| s.setup.as_ref().and_then(|s| s.plan.as_ref()?.uncommitted_tool_versions.clone()))
        .ok()
        .flatten();
    let closed = shown(cx);
    let _ = window.update(cx, |s, _, cx| s.setup_preview_tool_versions(cx));
    let open = shown(cx);
    send(cx, vec![]);
    snap(cx, "setup-tool-versions-preview");
    let _ = window.update(cx, |s, _, cx| s.setup_close_tool_versions(cx));
    check(
        "Commit .tool-versions shows the file before any commit, and Cancel commits nothing",
        offered.is_some() && closed == Some((false, false)) && open == Some((true, false)) && shown(cx) == Some((false, false)),
    );
    let _ = window.update(cx, |s, _, cx| {
        s.setup_preview_tool_versions(cx);
        s.setup.as_mut().unwrap().committing_tool_versions = true;
        s.setup_close_tool_versions(cx);
    });
    check("Cancel cannot dismiss a commit in progress", shown(cx) == Some((true, true)));
    // A project whose setup files are not in the last commit lists them, and a saved tool check
    // that found a tool missing says so.
    let rows = |cx: &mut gpui::AsyncApp| {
        window
            .update(cx, |s, _, _| {
                let plan = s.setup.as_ref()?.plan.as_ref()?;
                Some((plan.uncommitted.len(), plan.tool_check.as_ref().map(|c| (c.ok, c.tools.len()))))
            })
            .ok()
            .flatten()
    };
    stage(cx, "uncommitted");
    let uncommitted = rows(cx);
    send(cx, vec![]);
    snap(cx, "setup-uncommitted");
    stage(cx, "tools-missing");
    let missing = rows(cx);
    send(cx, vec![]);
    snap(cx, "setup-tools-missing");
    check(
        "the setup page lists the setup files that are not committed, and a tool the box lacks",
        uncommitted == Some((5, None)) && missing == Some((0, Some((false, 2)))),
    );
    // Fix missing tools shows the files that change before any write; Cancel writes nothing.
    let fixable = window
        .update(cx, |s, _, _| s.setup.as_ref()?.plan.as_ref()?.tool_check.as_ref().map(|c| c.fixable().len()))
        .ok()
        .flatten();
    let fixing = |cx: &mut gpui::AsyncApp| {
        window
            .update(cx, |s, _, _| s.setup.as_ref().map(|s| (s.fix.as_ref().map(|f| f.stage), s.choices.pin_tools)))
            .ok()
            .flatten()
    };
    stage(cx, "tools-fix");
    let review = fixing(cx);
    send(cx, vec![]);
    snap(cx, "setup-tools-fix");
    let _ = window.update(cx, |s, _, cx| s.setup_close_fix(cx));
    check(
        "Fix missing tools shows the changes before any write, and Cancel writes nothing",
        fixable == Some(1) && review == Some((Some(onboard::FixStage::Review), false)) && fixing(cx) == Some((None, false)),
    );
    // A fork in conflict is held from merging with words that name the rebase, and an isolated
    // one, which cannot rebase, keeps the plain words.
    let conflict = model::Fork { state: "conflict".into(), ..model::Fork::default() };
    let isolated = model::Fork { isolated: true, ..conflict.clone() };
    check(
        "a conflicting fork's hold names the rebase, and an isolated fork's does not",
        conflict.merge_hold().is_some_and(|why| why.contains("Rebase the fork"))
            && isolated.merge_hold().is_some_and(|why| !why.contains("Rebase")),
    );
    // A merge coop refused for the person's uncommitted checkout (exit 3) leaves the fork as it was,
    // not "Checks failed" with only Restart loop; any other failed merge still reads as one.
    let after_merge = |cx: &mut gpui::AsyncApp, exit: i32| {
        window
            .update(cx, |s, _, _| {
                // A fork of its own: the self-test merged the simulated ones by now.
                let f = model::Fork { name: "dirty-checkout".into(), state: "ready".into(), candidate: true, ..Default::default() };
                let op = {
                    let shared = s.demo.clone();
                    let world = shared.world.lock().unwrap_or_else(|e| e.into_inner());
                    demo::refused_merge(&world, "atlas-api", &f.name, exit)
                };
                let key = (true, "atlas-api".to_string(), f.name.clone());
                let kept = s.check_runs.insert(key.clone(), std::sync::Arc::new(op));
                let standing = views::review::standing_of(s, "atlas-api", &f);
                match kept {
                    Some(op) => s.check_runs.insert(key, op),
                    None => s.check_runs.remove(&key),
                };
                Some(standing)
            })
            .ok()
            .flatten()
    };
    let (dirty, other) = (after_merge(cx, model::MERGE_CHECKOUT_CHANGED), after_merge(cx, 1));
    check(
        "a merge refused for an uncommitted checkout is not a checks failure, and another failed merge is",
        dirty.is_some_and(|s| s != "Checks failed") && other == Some("Checks failed"),
    );
    // The question before a fork starts covers the window, and Escape closes it with no start.
    stage(cx, "ready");
    let asked = |cx: &mut gpui::AsyncApp| window.update(cx, |s, _, _| s.fork_ask.as_ref().map(|a| a.files.len())).ok().flatten();
    let _ = window.update(cx, |s, _, cx| {
        s.stage_fork_ask("atlas-api");
        cx.notify();
    });
    send(cx, vec![]);
    snap(cx, "fork-ask");
    let open = asked(cx);
    key(cx, "escape");
    check("a fork start in a project with uncommitted setup files asks first, and Escape cancels", open == Some(5) && asked(cx).is_none());
    // The setup task is filed for a project that got its first Coop files on this page, and
    // for no other: not before the files are written, and not for a project that had them.
    let files_task = |cx: &mut gpui::AsyncApp, written: bool| {
        window
            .update(cx, |s, _, _| {
                let setup = s.setup.as_mut()?;
                if written {
                    setup.plan.as_mut()?.initialized = true;
                }
                Some(setup.files_task())
            })
            .ok()
            .flatten()
    };
    stage(cx, "review");
    let before_writing = files_task(cx, false);
    let after_writing = files_task(cx, true);
    stage(cx, "ready");
    let had_files = files_task(cx, false);
    check(
        "finishing a first setup files the setup task, and a project that had Coop files gets none",
        (before_writing, after_writing, had_files) == (Some(false), Some(true), Some(false)),
    );
    let welcome = stage(cx, "welcome");
    send(cx, vec![]);
    snap(cx, "welcome");
    check("a first launch shows the welcome page alone", welcome == (true, true, None));
    let first = stage(cx, "first");
    send(cx, vec![]);
    snap(cx, "setup-first");
    let stopped = stage(cx, "stopped");
    let building = stage(cx, "building");
    send(cx, vec![]);
    snap(cx, "setup-building");
    let built = window.update(cx, |s, _, _| s.setup.as_ref().map(|s| s.base_progress())).ok().flatten();
    let waits = window.update(cx, |s, _, _| s.setup.as_ref().map(|s| s.sign_in_waits())).ok().flatten();
    check(
        "the sandbox build shows the step it reached, and a sign-in waits for it",
        building.2 == Some(onboard::Step::Connect) && built == Some(Some((8, 21))) && waits == Some(true),
    );
    let connect = stage(cx, "connect");
    let free = window.update(cx, |s, _, _| s.setup.as_ref().map(|s| s.sign_in_waits())).ok().flatten();
    check("a sign-in does not wait once no sandbox build runs", free == Some(false));
    check(
        "setup asks for the container runtime, then for it to run, then for an account",
        first == (false, true, Some(onboard::Step::GetRuntime)) && stopped.2 == Some(onboard::Step::StartRuntime) && connect.2 == Some(onboard::Step::Connect),
    );
    let review = stage(cx, "review");
    send(cx, vec![]);
    snap(cx, "setup-review");
    let shown = window.update(cx, |s, _, _| s.setup.as_ref().map(|s| (s.reviewing, s.open_rows().len() > 10))).ok().flatten();
    // "Hide the files", on the Project files line.
    click(cx, 1167., 368.);
    send(cx, vec![]);
    let hidden = window.update(cx, |s, _, _| s.setup.as_ref().map(|s| s.reviewing)).ok().flatten();
    if !(review.2 == Some(onboard::Step::Write) && shown == Some((true, true)) && hidden == Some(false)) {
        println!("setup review: stage {review:?}, shown {shown:?}, hidden {hidden:?}");
    }
    check("the files setup writes are shown with their content before they are written", review.2 == Some(onboard::Step::Write) && shown == Some((true, true)) && hidden == Some(false));
    // Pressed, not staged: the page moves down to the files, which open below the bottom edge.
    let _ = window.update(cx, |s, _, cx| s.setup_review(cx));
    // This window draws only when asked, and the page moves once the files are laid out.
    send(cx, vec![]);
    cx.background_executor().timer(Duration::from_millis(400)).await;
    send(cx, vec![]);
    let moved = window.update(cx, |s, _, cx| {
        let handle = s.scroll("setup-page").handle;
        let at = (f32::from(handle.offset().y), f32::from(handle.max_offset().y), s.setup.as_ref().map(|s| s.reviewing));
        handle.set_offset(Default::default());
        s.setup_review(cx);
        at
    }).ok();
    if !moved.is_some_and(|(y, max, open)| open == Some(true) && max > 0.0 && y < 0.0) { println!("      {moved:?}"); }
    check(
        "Look at the files brings the file list into view",
        moved.is_some_and(|(y, max, open)| open == Some(true) && max > 0.0 && y < 0.0),
    );
    let prepare = stage(cx, "prepare");
    let ready = stage(cx, "ready");
    send(cx, vec![]);
    snap(cx, "setup-ready");
    check("written files leave the sandbox to prepare, and then the project opens", prepare.2 == Some(onboard::Step::Prepare) && ready.2 == Some(onboard::Step::Open));
    // A second project's setup has the window to itself too, and Back leaves the page.
    let add = stage(cx, "add");
    let _ = window.update(cx, |s, _, cx| s.setup_close(cx));
    send(cx, vec![]);
    let closed = window.update(cx, |s, _, _| s.setup.is_none()).unwrap_or(false);
    check("another project's setup hides the rail, and Back closes it", add == (false, true, Some(onboard::Step::Write)) && closed);
    // A stopped runtime is one line with a way to start it, beside whatever else was not read.
    let _ = window.update(cx, |s, _, cx| {
        {
            let shared = s.shared().clone();
            let mut w = shared.world.lock().unwrap_or_else(|e| e.into_inner());
            (w.runtime_down, w.notes) = (true, vec!["Usage unavailable. Any figures shown are from the last successful read.".into()]);
        }
        s.go(Page::Overview, cx);
    });
    send(cx, vec![]);
    snap(cx, "runtime-down");
    // With no account signed in, the Accounts page offers each agent's sign-in and the rail says so.
    let signed_out = window
        .update(cx, |s, _, cx| {
            let shared = s.shared().clone();
            let out = {
                let mut w = shared.world.lock().unwrap_or_else(|e| e.into_inner());
                (w.runtime_down, w.notes) = (false, Vec::new());
                let before = w.signed_out();
                w.providers.clear();
                (before, w.signed_out())
            };
            s.go(Page::Accounts, cx);
            out
        })
        .unwrap_or((true, false));
    send(cx, vec![]);
    snap(cx, "signed-out");
    check("a Mac with accounts read and none signed in is told apart from one with accounts", signed_out == (false, true));
    let _ = window.update(cx, |s, _, cx| s.go(Page::Review, cx));
    send(cx, vec![]);
    snap(cx, "review-list");
    println!("{}", if failed == 0 { "all checks passed".to_string() } else { format!("{failed} checks failed") });
    failed == 0
}

/// Comments on a real project's newest commit that closed a task and sends
/// the comment, which runs `coop tasks add` there. Meant for a throwaway
/// project.
async fn comment_for_real(window: WindowHandle<Shell>, text: String, cx: &mut gpui::AsyncApp) -> bool {
    let newest = |cx: &mut gpui::AsyncApp| {
        window
            .update(cx, |shell, _, _| {
                shell.shared().world.lock().ok().and_then(|w| w.shipped.first().map(|c| (c.project.clone(), c.sha.clone())))
            })
            .ok()
            .flatten()
    };
    let mut waited = 0;
    while newest(cx).is_none() && waited < 60 {
        cx.background_executor().timer(Duration::from_millis(500)).await;
        waited += 1;
    }
    let Some((project, sha)) = newest(cx) else {
        println!("FAIL  no commit with a Coop-Task trailer appeared within 30 seconds");
        return false;
    };
    let _ = window.update(cx, |shell, _, cx| shell.open_commit(&project, &sha, cx));
    let row = |cx: &mut gpui::AsyncApp| {
        window
            .update(cx, |shell, _, _| shell.open_rows().and_then(|rows| (0..rows.len()).find(|ix| model::row_place(&rows, *ix).is_some())))
            .ok()
            .flatten()
    };
    waited = 0;
    while row(cx).is_none() && waited < 40 {
        cx.background_executor().timer(Duration::from_millis(250)).await;
        waited += 1;
    }
    let Some(row) = row(cx) else {
        println!("FAIL  the commit's diff has no line to comment on");
        return false;
    };
    let _ = window.update(cx, |shell, _, cx| {
        shell.composing = Some(row);
        shell.comment_input.update(cx, |input, cx| input.set_text(&text, cx));
        shell.add_comment(cx);
        shell.send_review(cx);
    });
    for _ in 0..40 {
        cx.background_executor().timer(Duration::from_millis(250)).await;
        let (sending, said, sent) = window
            .update(cx, |shell, _, _| {
                (
                    shell.sending,
                    shell.toast.as_ref().map(|t| t.text.to_string()),
                    shell.open_comments().first().and_then(|c| c.sent.clone()),
                )
            })
            .unwrap_or((false, None, None));
        if !sending {
            println!("the window said: {}", said.unwrap_or_default());
            println!("the comment went to: {}", sent.clone().unwrap_or_else(|| "nowhere".into()));
            return sent.is_some_and(|id| id.starts_with("20"));
        }
    }
    println!("FAIL  coop did not add the task within 10 seconds");
    false
}

/// Signs and pushes a real project's branch through the window: wait for its
/// commits to show, ask, confirm, wait, and print what was printed. Meant for
/// a throwaway project whose remote is a folder on this Mac, because the
/// commits do get pushed.
async fn push_for_real(window: WindowHandle<Shell>, cx: &mut gpui::AsyncApp) -> bool {
    let waiting = |cx: &mut gpui::AsyncApp| {
        window
            .update(cx, |shell, _, _| {
                shell.shared().world.lock().ok().and_then(|w| {
                    w.projects.iter().find_map(|p| {
                        p.branch
                            .as_ref()
                            .filter(|b| !b.ahead.is_empty() && !b.upstream.is_empty())
                            .map(|b| (p.name.clone(), b.ahead.len(), b.unsigned()))
                    })
                })
            })
            .ok()
            .flatten()
    };
    let mut found = None;
    for _ in 0..80 {
        found = waiting(cx);
        if found.is_some() {
            break;
        }
        cx.background_executor().timer(Duration::from_millis(500)).await;
    }
    let Some((project, ahead, unsigned)) = found else {
        println!("FAIL  no branch with commits to push appeared within 40 seconds");
        return false;
    };
    println!("{project}: {ahead} ahead, {unsigned} unsigned");
    let _ = window.update(cx, |shell, _, cx| {
        shell.open_branch(&project, cx);
        shell.ask_push(vec![project.clone()], false, cx);
    });
    let mut exit = None;
    for _ in 0..480 {
        cx.background_executor().timer(Duration::from_millis(250)).await;
        exit = window.update(cx, |shell, _, _| shell.op.as_ref().and_then(|op| op.state.lock().ok().and_then(|s| s.exit))).ok().flatten();
        if exit.is_some() {
            break;
        }
    }
    let lines = window
        .update(cx, |shell, _, _| shell.op.as_ref().and_then(|op| op.state.lock().ok().map(|s| s.lines.clone())).unwrap_or_default())
        .unwrap_or_default();
    println!("--- what was printed");
    for line in &lines {
        println!("{line}");
    }
    println!("--- exit {exit:?}");
    // The branch is read again within a few seconds of the command ending.
    let mut left = ahead;
    for _ in 0..60 {
        cx.background_executor().timer(Duration::from_millis(500)).await;
        left = window
            .update(cx, |shell, _, _| {
                shell
                    .shared()
                    .world
                    .lock()
                    .ok()
                    .and_then(|w| w.project(&project).and_then(|p| p.branch.as_ref().map(|b| b.ahead.len())))
                    .unwrap_or(0)
            })
            .unwrap_or(0);
        if left == 0 {
            break;
        }
    }
    println!("commits still ahead after the push: {left}");
    let said = window.update(cx, |shell, _, _| shell.toast.as_ref().map(|t| t.text.to_string())).ok().flatten().unwrap_or_default();
    println!("the window said: {said}");
    exit == Some(0) && left == 0
}

/// Answers a real project's first blocked task through the window, the way a
/// person would: open it, type, press enter. Meant for a throwaway project.
async fn answer_for_real(window: WindowHandle<Shell>, answer: String, cx: &mut gpui::AsyncApp) -> bool {
    use gpui::{Keystroke, Modifiers};
    let any: gpui::AnyWindowHandle = window.into();
    let blocked = |cx: &mut gpui::AsyncApp| {
        window
            .update(cx, |shell, _, _| shell.shared().world.lock().map(|w| w.needs.iter().filter(|n| n.task.is_some()).count()).unwrap_or(0))
            .unwrap_or(0)
    };
    let mut waited = 0;
    while blocked(cx) == 0 && waited < 60 {
        cx.background_executor().timer(Duration::from_millis(500)).await;
        waited += 1;
    }
    if blocked(cx) == 0 {
        println!("FAIL  no blocked task appeared within 30 seconds");
        return false;
    }
    let _ = window.update(cx, |shell, _, cx| shell.open_first_blocked(cx));
    let _ = cx.update_window(any, |_, window, cx| window.draw(cx).clear(cx));
    // Dispatch through GPUI's input handler too. A raw key-down alone only runs actions.
    for c in answer.chars() {
        let _ = cx.update_window(any, |_, window, cx| {
            window.draw(cx).clear(cx);
            window.dispatch_keystroke(
                Keystroke { modifiers: Modifiers::default(), key: c.to_lowercase().to_string(), key_char: Some(c.to_string()) },
                cx,
            );
        });
    }
    let typed = window.update(cx, |shell, _, cx| shell.answer_input.read(cx).text()).unwrap_or_default();
    if typed != answer {
        println!("FAIL  the answer field did not receive the expected text");
        return false;
    }
    let _ = cx.update_window(any, |_, window, cx| {
        window.draw(cx).clear(cx);
        window.dispatch_keystroke(Keystroke::parse("enter").unwrap(), cx);
    });
    for _ in 0..40 {
        cx.background_executor().timer(Duration::from_millis(250)).await;
        let (sending, said) =
            window.update(cx, |shell, _, _| (shell.sending, shell.toast.as_ref().map(|t| t.text.to_string()))).unwrap_or((false, None));
        if !sending {
            let said = said.unwrap_or_default();
            println!("the window said: {said}");
            return said.starts_with("Answered");
        }
    }
    println!("FAIL  coop did not answer within 10 seconds");
    false
}

/// Has a real project's first todo task worked in the project folder by its conversation's
/// agent, through the window, and prints what was said. Meant for a throwaway project: it makes
/// a model call and the agent commits there.
async fn work_for_real(window: WindowHandle<Shell>, cx: &mut gpui::AsyncApp) -> bool {
    let todo = |cx: &mut gpui::AsyncApp| {
        window
            .update(cx, |shell, _, _| {
                shell.shared().world.lock().ok().and_then(|w| {
                    w.projects
                        .iter()
                        .find_map(|p| p.tasks.iter().find(|t| t.state == model::TaskState::Todo).map(|t| (p.name.clone(), t.id.clone())))
                })
            })
            .ok()
            .flatten()
    };
    let mut found = None;
    for _ in 0..60 {
        found = todo(cx);
        if found.is_some() {
            break;
        }
        cx.background_executor().timer(Duration::from_millis(500)).await;
    }
    let Some((project, id)) = found else {
        println!("FAIL  no todo task appeared within 30 seconds");
        return false;
    };
    let _ = window.update(cx, |shell, _, cx| {
        shell.open_task(&project, &id, cx);
        shell.work_here(&project, &id, cx);
    });
    let key = (project.clone(), id.clone());
    let mut done = false;
    for tick in 0..1200 {
        cx.background_executor().timer(Duration::from_millis(500)).await;
        let state = window.update(cx, |shell, _, _| shell.threads.get(&key).map(|t| (t.busy(), t.items().len()))).ok().flatten();
        if tick % 40 == 0 {
            println!("  {}s: {state:?}", tick / 2);
        }
        if matches!(state, Some((false, n)) if n > 1) && tick > 10 {
            done = true;
            break;
        }
    }
    let items = window.update(cx, |shell, _, _| shell.threads.get(&key).map(|t| t.items()).unwrap_or_default()).unwrap_or_default();
    for item in items.iter() {
        let (who, text) = match item {
            acp::Item::You(t) => ("you", t),
            acp::Item::Agent(t) => ("agent", t),
            acp::Item::Tool(t) => ("tool", t),
            acp::Item::Coop(t) => ("coop", t),
            acp::Item::Note(t) => ("note", t),
        };
        println!("{who}: {}", text.chars().take(400).collect::<String>().replace('\n', " | "));
    }
    cx.background_executor().timer(Duration::from_millis(6000)).await;
    let state = window
        .update(cx, |shell, _, _| {
            shell
                .shared()
                .world
                .lock()
                .ok()
                .and_then(|w| w.project(&project).and_then(|p| p.find_task(&id)).map(|t| format!("{:?}", t.state)))
        })
        .ok()
        .flatten();
    println!("task state: {state:?}; finished: {done}");
    done
}

/// Merges a real project's fork through the window: open it, read its
/// review, run the merge, wait, and print what coop said. Meant for a
/// throwaway project, because it changes the branch and deletes the fork.
/// Sets a real folder up the way the setup page does: opens it, reads coop's plan and
/// readiness, looks at the files, writes them, and checks coop then has nothing left to do.
/// It signs in to nothing, builds nothing and does not add the project to the window's list.
async fn setup_for_real(window: WindowHandle<Shell>, dir: String, cx: &mut gpui::AsyncApp) -> bool {
    let wait = |_: &mut gpui::AsyncApp, what: &'static str, ready: fn(&onboard::Setup) -> bool| {
        let window = window;
        async move |cx: &mut gpui::AsyncApp| {
            for _ in 0..120 {
                let done = window.update(cx, |shell, _, _| shell.setup.as_ref().is_some_and(ready)).unwrap_or(false);
                if done {
                    return true;
                }
                cx.background_executor().timer(Duration::from_millis(250)).await;
            }
            println!("FAIL  {what} within 30 seconds");
            false
        }
    };
    let _ = window.update(cx, |shell, _, cx| shell.open_folders(vec![dir.clone()], cx));
    if !wait(cx, "the plan and the readiness check did not arrive", |s| s.plan.is_some() && s.check.is_some())(cx).await {
        let said = window.update(cx, |shell, _, _| shell.toast.as_ref().map(|t| t.text.to_string())).ok().flatten();
        println!("the window said: {said:?}");
        return false;
    }
    let first = window
        .update(cx, |shell, _, _| {
            let shared = shell.shared().clone();
            let w = shared.world.lock().unwrap_or_else(|e| e.into_inner());
            shell.setup.as_ref().map(|s| (s.step(&w), s.plan.as_ref().map(|p| (p.ready, p.files().count(), p.effects.len())), s.check.clone()))
        })
        .ok()
        .flatten();
    println!("opened: {first:?}");
    let Some((_, Some((true, files, _)), _)) = first else {
        println!("FAIL  the plan is not ready to write");
        return false;
    };
    if files == 0 {
        println!("FAIL  the plan lists no files");
        return false;
    }
    let rows = window
        .update(cx, |shell, _, cx| {
            shell.setup_review(cx);
            shell.setup.as_ref().map(|s| (s.reviewing, s.open_file.clone(), s.open_rows().len()))
        })
        .ok()
        .flatten();
    println!("review: {rows:?}");
    if !matches!(rows, Some((true, Some(_), n)) if n > 0) {
        println!("FAIL  the review shows no file content");
        return false;
    }
    let _ = window.update(cx, |shell, _, cx| shell.setup_apply(None, cx));
    if !wait(cx, "the files were not written and read back", |s| !s.applying && !s.planning && (s.apply_error.is_some() || s.plan.as_ref().is_some_and(|p| p.done())))(cx).await {
        return false;
    }
    let after = window
        .update(cx, |shell, _, _| {
            let shared = shell.shared().clone();
            let w = shared.world.lock().unwrap_or_else(|e| e.into_inner());
            shell.setup.as_ref().map(|s| (s.step(&w), s.apply_error.clone().map(|e| e.1), s.plan.as_ref().is_some_and(|p| p.done())))
        })
        .ok()
        .flatten();
    println!("written: {after:?}");
    let on_disk = std::path::Path::new(&dir).join(".agent/project.yaml").is_file() && std::path::Path::new(&dir).join("AGENTS.md").is_file();
    if !matches!(after, Some((_, None, true))) || !on_disk {
        println!("FAIL  setup did not finish: on disk {on_disk}");
        return false;
    }
    println!("ok  the folder is set up");
    true
}

async fn land_for_real(window: WindowHandle<Shell>, fork: String, kind: model::OpKind, cx: &mut gpui::AsyncApp) -> bool {
    let project = |cx: &mut gpui::AsyncApp| {
        let fork = fork.clone();
        window
            .update(cx, |shell, _, _| {
                shell
                    .shared()
                    .world
                    .lock()
                    .ok()
                    .and_then(|w| w.projects.iter().find(|p| p.forks.iter().any(|f| f.name == fork)).map(|p| p.name.clone()))
            })
            .ok()
            .flatten()
    };
    let mut name = None;
    for _ in 0..80 {
        name = project(cx);
        if name.is_some() {
            break;
        }
        cx.background_executor().timer(Duration::from_millis(500)).await;
    }
    let Some(name) = name else {
        println!("FAIL  no project with a fork named {fork} appeared within 40 seconds");
        return false;
    };
    let _ = window.update(cx, |shell, _, cx| shell.open_fork(&name, &fork, cx));
    let mut review = (0, 0);
    for _ in 0..60 {
        cx.background_executor().timer(Duration::from_millis(500)).await;
        review = window
            .update(cx, |shell, _, _| shell.review.as_ref().map(|r| (r.commits.len(), r.diff.rows.len())).unwrap_or((0, 0)))
            .unwrap_or((0, 0));
        if review.0 > 0 {
            break;
        }
    }
    println!("review read: {} commits, {} diff rows", review.0, review.1);
    if review.0 == 0 {
        println!("FAIL  coop fork review printed no commits");
        return false;
    }
    let _ = window.update(cx, |shell, _, cx| shell.start_op(kind, cx));
    let mut exit = None;
    for _ in 0..1200 {
        cx.background_executor().timer(Duration::from_millis(250)).await;
        exit = window.update(cx, |shell, _, _| shell.op.as_ref().and_then(|op| op.state.lock().ok().and_then(|s| s.exit))).ok().flatten();
        if exit.is_some() {
            break;
        }
    }
    let lines = window
        .update(cx, |shell, _, _| shell.op.as_ref().and_then(|op| op.state.lock().ok().map(|s| s.lines.clone())).unwrap_or_default())
        .unwrap_or_default();
    println!("--- what coop printed");
    for line in &lines {
        println!("{line}");
    }
    println!("--- exit {exit:?}");
    // What the Checks tab makes of that output.
    let json =
        window.update(cx, |shell, _, _| shell.op.as_ref().and_then(|op| op.state.lock().ok().and_then(|s| s.json.clone()))).ok().flatten();
    let read = model::read_check_run(&lines, exit, json.as_deref());
    println!("--- read as: rebase {:?}, project checks {:?}, {} lines of their output", read.rebase, read.gate, read.gate_lines.len());
    for c in &read.checks {
        println!("  check {:?} {:?}: {:?} exit {:?}, {} lines", c.name, c.command, c.state, c.exit, c.lines.len().max(c.output.len()));
    }
    for line in &lines[read.gate_lines.clone()] {
        println!("  | {line}");
    }
    exit == Some(0)
}

/// Where a blocked attempt's mark sits on the throughput chart right now, for
/// the checks that point at one. The chart keeps moving, so this is good for
/// the next frame only.
fn blocked_mark(shell: &Shell) -> Option<gpui::Point<gpui::Pixels>> {
    let place = shell.chart_box.get();
    let world = shell.shared().world.lock().ok()?;
    let traffic = world.throughput(&shell.scope);
    let window_s = if shell.page == Page::Network { 120.0 } else { 90.0 };
    let end = model::now() - traffic.lag;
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
