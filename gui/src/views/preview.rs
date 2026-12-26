//! A preview: the dev server of a project's checkout, or of one of its forks run from the fork's
//! own folder, as every page that offers it reads it (Overview, Boxes, Review). Starting goes
//! through the start review beside the page (`Shell::start_preview`); this file reads what runs and
//! draws the controls. Open preview opens only the addresses the container runtime reports for
//! the preview's box, the ones the Boxes rows open.

use std::sync::Arc;

use gpui::{Context, Div, IntoElement, SharedString, div, prelude::*, px, relative};

use super::boxes::PortLink;
use crate::controls::{ButtonSize, menu_row, split_button};
use crate::model::*;
use crate::start::console_label;
use crate::theme::{self, MONO};
use crate::ui::*;
use crate::{demo, views};

pub enum State {
    /// The project has no dev server command.
    NotSetUp,
    Stopped,
    /// coop reads the start's review, the panel asks, or the approved start runs and no box
    /// serves yet.
    Starting,
    /// Its box runs, with the addresses it publishes.
    Running(Vec<PortLink>),
    /// The last start ended in failure: its console, and its last lines.
    Failed(Arc<Console>, Vec<String>),
}

/// The folder a preview starts in: the project's, or the fork's of that exact name.
pub fn folder(w: &World, project: &str, fork: Option<&str>) -> Option<String> {
    let p = w.project(project)?;
    match fork {
        Some(name) => p.forks.iter().find(|f| f.name == name).map(|f| f.path.clone()),
        None => Some(p.path.clone()),
    }
}

/// The boxes that serve a preview. A fork's dev server runs as the fork's interactive box, labelled
/// as a dev server.
fn servers<'w>(w: &'w World, project: &'w str, fork: Option<&'w str>) -> impl Iterator<Item = &'w BoxStat> {
    w.boxes.iter().filter(move |b| {
        !b.internal
            && b.group == project
            && match fork {
                None => b.is_dev_server(),
                Some(name) => b.label == "Dev server" && b.role.strip_prefix("fork ") == Some(name),
            }
    })
}

pub fn running(w: &World, project: &str, fork: Option<&str>) -> bool {
    servers(w, project, fork).next().is_some()
}

/// What `coop stop` calls the preview's boxes.
pub fn server_ids(w: &World, project: &str, fork: Option<&str>) -> Vec<String> {
    let mut ids: Vec<String> = servers(w, project, fork).filter_map(|b| b.exec.clone()).collect();
    ids.dedup();
    ids
}

/// Whether this box serves a preview, the project's or a fork's: `coop stop <id>` ends it, as
/// Stop preview does, and leaves a fork's loop running.
pub fn serves(w: &World, b: &BoxStat) -> bool {
    b.exec.as_ref().is_some_and(|id| server_ids(w, &b.group, b.role.strip_prefix("fork ")).contains(id))
}

/// The name Stop preview's first press is armed under.
pub fn stop_key(project: &str, fork: Option<&str>) -> String {
    format!("preview:{project}:{}", fork.unwrap_or(""))
}

/// Set up project, for a new project with no dev server command: it files a task for the project's
/// agent to set up its box, services and dev server. Offered on the Setup page and on an empty
/// Tasks board, never in a title row.
pub fn set_up_button(size: ButtonSize, project: &str, cx: &mut Context<Shell>) -> gpui::Stateful<Div> {
    let project = project.to_string();
    size
        .button("preview-set-up", "Set up project", false)
        .tipped("Files a task for the project’s agent: set up the tools its box needs, its services and the command that starts its dev server.")
        .on_click(cx.listener(move |this, _, _, cx| this.set_up_preview(&project, cx)))
}

/// Whether a preview can start: a fork starts its dev server from its own project file, which may
/// lack a command the project's file has, or have one the project's lacks.
pub fn has_server(p: &Project, fork: Option<&str>) -> bool {
    fork.and_then(|name| p.forks.iter().find(|f| f.name == name)).and_then(|f| f.dev_server).unwrap_or(p.dev_server)
}

pub fn state(shell: &Shell, w: &World, p: &Project, fork: Option<&str>) -> State {
    if !has_server(p, fork) {
        return State::NotSetUp;
    }
    if running(w, &p.name, fork) {
        // A fork's addresses are its own, so the project's port names do not fit them.
        let named = fork.is_none().then_some(p);
        return State::Running(servers(w, &p.name, fork).flat_map(|b| b.ports.iter()).map(|a| PortLink::new(a, named)).collect());
    }
    let review = shell.start_review.as_ref().filter(|s| s.project == p.name && s.fork.as_deref() == fork);
    let reviewing = review.is_some_and(|s| s.done().is_none());
    let Some(dir) = folder(w, &p.name, fork) else { return State::Stopped };
    let label = console_label(&p.name, fork);
    // The newest start of this preview in the console.
    let last = shell.consoles.iter().rev().find(|c| c.label == label && c.dir == dir);
    let ended = last.map(|c| {
        let text = c.text.lock().unwrap_or_else(|e| e.into_inner());
        (text.exit, last_lines(&text.lines))
    });
    match (last, ended) {
        (Some(_), Some((None, _))) => State::Starting,
        _ if reviewing => State::Starting,
        // A start coop refused reopens its review, which says so in the app's words.
        (Some(console), Some((Some(code), lines))) if code != 0 && review.is_none() => State::Failed(console.clone(), lines),
        _ => State::Stopped,
    }
}

/// The last few lines a failed start printed, for its notice.
/// The program's output, not the app's words: escape codes and control characters removed, each
/// line clipped to `OUTPUT_CHARS`.
fn last_lines(lines: &[String]) -> Vec<String> {
    let mut said: Vec<String> = lines
        .iter()
        .rev()
        .map(|l| plain_line(l).trim().to_string())
        .filter(|l| !l.is_empty())
        .take(OUTPUT_ROWS)
        .map(|l| match l.char_indices().nth(OUTPUT_CHARS) {
            Some((at, _)) => format!("{}…", &l[..at]),
            None => l,
        })
        .collect();
    said.reverse();
    said
}

/// How much of a failed start's output its notice shows.
const OUTPUT_ROWS: usize = 3;
const OUTPUT_CHARS: usize = 200;

/// What a control names: "fork quota", or the project.
fn what(project: &str, fork: Option<&str>) -> String {
    fork.map_or_else(|| project.to_string(), |f| format!("fork {f}"))
}

/// The preview's buttons, for a page's title row or a fork's header: Start preview, a busy state
/// while it starts, then Open preview (with a menu when it has several addresses) and Stop preview.
/// A project with no dev server command shows none: Set up project is offered only where a project
/// is new (its Setup page and an empty Tasks board), never in a title row.
pub fn control(shell: &Shell, w: &World, p: &Project, fork: Option<&str>, cx: &mut Context<Shell>) -> Div {
    let row = div().flex().flex_none().items_center().gap(px(theme::SPACE_8));
    let (project, owned) = (p.name.clone(), fork.map(String::from));
    let named = what(&p.name, fork);
    match state(shell, w, p, fork) {
        State::NotSetUp if fork.is_some() => row.child(ButtonSize::REGULAR.idle(
            "preview-start",
            "Start preview",
            if p.dev_server {
                format!("This fork’s own project file has no dev server command, so there is nothing to preview. {} has one, added after the fork was made.", p.name)
            } else {
                format!("{} has no dev server command, so there is nothing to preview", p.name)
            },
        )),
        State::NotSetUp => row,
        State::Starting => row.child(ButtonSize::REGULAR.busy_as("preview-start", Glyph::Boxes, "Starting…")),
        State::Stopped | State::Failed(..) => row.child(
            ButtonSize::REGULAR.button("preview-start", "Start preview", false)
                .track_scroll(&shell.scroll("preview-start").handle)
                .tipped(format!("Starts {named}’s dev server. Its questions are asked beside the page."))
                .on_click(cx.listener(move |this, _, _, cx| this.start_preview(&project, owned.as_deref(), cx))),
        ),
        State::Running(links) => row.child(open_button(shell, &links, &named, cx)).child(stop_button(shell, &p.name, fork, cx)),
    }
}

/// Stop preview: a running preview is work it interrupts, so it stops on a second press within
/// six seconds.
pub fn stop_button(shell: &Shell, project: &str, fork: Option<&str>, cx: &mut Context<Shell>) -> gpui::Stateful<Div> {
    let armed = shell.delete_waits(&stop_key(project, fork));
    let named = what(project, fork);
    let (project, fork) = (project.to_string(), fork.map(String::from));
    // A second press stops it: the same words in red, so the button keeps its width.
    if armed { ButtonSize::REGULAR.danger("preview-stop", "Stop preview") } else { ButtonSize::REGULAR.button("preview-stop", "Stop preview", false) }
        .track_scroll(&shell.scroll("preview-stop").handle)
        .tipped(if armed { "Press again to stop it".to_string() } else { format!("Stops {named}’s dev server. Press twice.") })
        .on_click(cx.listener(move |this, _, _, cx| this.stop_preview(&project, fork.as_deref(), cx)))
}

/// Open preview: the first address, and a menu of all of them when there are several.
fn open_button(shell: &Shell, links: &[PortLink], named: &str, cx: &mut Context<Shell>) -> Div {
    let Some(first) = links.first().cloned() else {
        return div().child(ButtonSize::REGULAR.idle("preview-open", "Open preview", "co:op has not reported this preview’s address yet"));
    };
    let face = ButtonSize::REGULAR.button("preview-open", "Open preview", false)
        .tipped(first.hint())
        .on_click(cx.listener(move |this, _, _, cx| first.open(this, cx)));
    if links.len() == 1 {
        return div().child(face);
    }
    let menu = format!("preview:{named}");
    let open = shell.run_menu == Some("preview") && shell.ports_of.as_deref() == Some(menu.as_str());
    let rows: Vec<_> = links
        .iter()
        .enumerate()
        .map(|(i, link)| {
            let (link, label) = (link.clone(), link.name.clone().unwrap_or_else(|| link.label.clone()));
            menu_row(SharedString::from(format!("preview-port-{i}")), None, label, Some(link.url.clone()), false)
                .font_family(MONO)
                .tipped(link.hint())
                .on_click(cx.listener(move |this, _, _, cx| {
                    this.shut_run_menu(cx);
                    link.open(this, cx)
                }))
        })
        .collect();
    split_button(
        face,
        ButtonSize::REGULAR.arrow("preview-more", false, open).on_click(cx.listener(move |this, _, _, cx| {
            this.ports_of = Some(menu.clone());
            this.toggle_run_menu("preview", "", cx)
        })),
    )
    .when(open, |d| {
        let card = crate::pieces::menu_card("menu-preview", 300., cx).top(relative(1.)).right_0().below_gap(theme::SPACE_4);
        d.child(gpui::deferred(card.children(rows)).with_priority(2))
    })
}

/// A start that failed: the shared notice with its last lines, and its log in the console.
pub fn failed_notice(shell: &Shell, w: &World, p: &Project, fork: Option<&str>, cx: &mut Context<Shell>) -> Option<Div> {
    let State::Failed(console, lines) = state(shell, w, p, fork) else { return None };
    let (title, said) = failed_words(&p.name, fork, !lines.is_empty());
    let head = notice(Tone::Fail, title, said).items_center().child(
        ButtonSize::REGULAR.button("preview-log", "Show the log", false)
            .tipped("Shows the dev server’s output in the console")
            .on_click(cx.listener(move |this, _, _, cx| this.show_console(console.clone(), cx))),
    );
    Some(div().flex().flex_col().gap(px(theme::SPACE_4)).child(head).when(!lines.is_empty(), |d| d.child(output_rows(lines))))
}

/// The failed notice's title and sentence: the app's own words only. The dev server's lines follow
/// below it as output, so nothing the project prints reads as the app speaking.
fn failed_words(project: &str, fork: Option<&str>, output: bool) -> (String, &'static str) {
    let said = if output { "Its dev server stopped. Its last output:" } else { "Its dev server stopped." };
    (format!("{}'s preview did not start", what(project, fork)), said)
}

/// A failed start's last output lines, one row each in the fixed font, inset as program output.
fn output_rows(lines: Vec<String>) -> Div {
    div()
        .px(px(theme::SPACE_12))
        .py(px(theme::SPACE_8))
        .rounded(px(theme::RADIUS_10))
        .bg(theme::inset())
        .border_1()
        .border_color(theme::ring())
        .flex()
        .flex_col()
        .text_color(theme::body())
        .children(lines.into_iter().map(|l| div().min_w_0().font_family(MONO).type_sm().clipped(l)))
}

/// With every project in view: each project whose preview runs, and its Open button.
pub fn running_list(shell: &Shell, w: &World, cx: &mut Context<Shell>) -> Option<Div> {
    let live: Vec<(&Project, Vec<PortLink>)> = w
        .projects
        .iter()
        .filter(|p| shell.scope.has_project(&p.name))
        .filter_map(|p| match state(shell, w, p, None) {
            State::Running(links) => Some((p, links)),
            _ => None,
        })
        .collect();
    if live.is_empty() {
        return None;
    }
    Some(panel().flex().flex_col().child(panel_head("Previews", div())).children(live.into_iter().enumerate().map(|(i, (p, links))| {
        let first = links.first().cloned();
        let address = first.as_ref().map(|l| l.label.clone()).unwrap_or_default();
        div()
            .px(px(theme::SPACE_16))
            .py(px(theme::SPACE_8))
            .flex()
            .items_center()
            .gap(px(theme::SPACE_12))
            .border_t_1()
            .border_color(theme::rule())
            .child(div().flex_none().type_md().text_color(theme::text()).child(p.name.clone()))
            .child(div().flex_1().min_w_0().font_family(MONO).type_sm().text_color(theme::muted()).clipped(address))
            .child(match first {
                Some(link) => ButtonSize::SMALL.button(("preview-open-row", i), "Open", false)
                    .tipped(link.hint())
                    .on_click(cx.listener(move |this, _, _, cx| link.open(this, cx))),
                None => ButtonSize::SMALL.idle(("preview-open-row", i), "Open", "co:op has not reported this preview’s address yet"),
            })
            .into_any_element()
    })))
}

impl Shell {
    /// Stop preview, on its second press within six seconds, as a running preview is work it
    /// interrupts. A preview this window started stops as closing its console tab stops it; one
    /// started elsewhere stops with `coop stop <id>`, run in the project's folder.
    pub fn stop_preview(&mut self, project: &str, fork: Option<&str>, cx: &mut Context<Self>) {
        let key = views::preview::stop_key(project, fork);
        if !self.delete_waits(&key) {
            self.delete_armed = Some((key, std::time::Instant::now()));
            return cx.notify();
        }
        self.delete_armed = None;
        // The person stopped it: its exit is never read as a refused start.
        if self.start_handed.as_ref().is_some_and(|(s, _, _)| s.project == project && s.fork.as_deref() == fork) {
            self.start_handed = None;
        }
        let (dir, ids) = {
            let world = self.shared().world.lock().unwrap_or_else(|e| e.into_inner());
            (views::preview::folder(&world, project, fork), views::preview::server_ids(&world, project, fork))
        };
        let console = dir.and_then(|dir| self.active_console(&crate::start::console_label(project, fork), &dir));
        if let Some(console) = &console {
            self.remove_console(console);
        }
        if self.mode == Mode::Demo {
            self.demo.update(|w| demo::serve(w, project, fork, false));
            return self.say("Simulated: the preview is stopped", cx);
        }
        if console.is_some() {
            return self.say("Preview stopped", cx);
        }
        self.stop_box(project, None, ids, false, cx);
    }

    /// Set up project, for a project with no dev server command: a task for its agent, filed as the
    /// Super Agent's task offer files one.
    pub fn set_up_preview(&mut self, project: &str, cx: &mut Context<Self>) {
        let Some(dir) = self.project_path(project) else { return };
        self.add_task(&dir, SET_UP_PROJECT, None, cx);
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn a_fork_is_previewed_from_its_own_dev_server_setting() {
        let fork = |name: &str, own: Option<bool>| crate::model::Fork { name: name.into(), dev_server: own, ..Default::default() };
        let mut p = Project { name: "web".into(), dev_server: true, forks: vec![fork("old", Some(false)), fork("new", Some(true)), fork("unsaid", None)], ..Default::default() };
        assert!(has_server(&p, None));
        assert!(!has_server(&p, Some("old")), "a fork made before the project got its command has none");
        assert!(has_server(&p, Some("new")));
        assert!(has_server(&p, Some("unsaid")), "with no word from coop the project's setting stands");
        p.dev_server = false;
        assert!(!has_server(&p, None));
        assert!(has_server(&p, Some("new")), "a fork that adds the command can be previewed");
        assert!(!has_server(&p, Some("unsaid")));
    }

    fn world() -> World {
        let fork = |name: &str| Fork { name: name.into(), path: format!("/forks/{name}"), ..Default::default() };
        let web = Project { name: "web".into(), path: "/web".into(), dev_server: true, forks: vec![fork("quota")], ..Default::default() };
        let server = |role: &str, exec: &str, port: &str| BoxStat {
            group: "web".into(),
            label: "Dev server".into(),
            role: role.into(),
            exec: Some(exec.into()),
            ports: vec![port.into()],
            ..Default::default()
        };
        World { projects: vec![web], boxes: vec![server("session", "main", "localhost:41730"), server("fork quota", "fq", "localhost:41835")], ..Default::default() }
    }

    #[test]
    fn a_fork_s_preview_and_the_project_s_are_told_apart() {
        let mut w = world();
        assert!(running(&w, "web", None) && running(&w, "web", Some("quota")));
        assert_eq!(server_ids(&w, "web", None), ["main"]);
        assert_eq!(server_ids(&w, "web", Some("quota")), ["fq"]);
        // Another fork's name, or a name that only starts like one, is not this fork's preview.
        assert!(!running(&w, "web", Some("quot")) && !running(&w, "web", Some("other")));
        // The project's preview stopping leaves the fork's running, and the other way around.
        w.boxes.retain(|b| b.role != "session");
        assert!(!running(&w, "web", None) && running(&w, "web", Some("quota")));
        assert_ne!(stop_key("web", None), stop_key("web", Some("quota")));
    }

    #[test]
    fn a_boxes_row_stops_its_own_box_a_dev_server_by_id_and_a_fork_s_loop_by_name() {
        let mut w = world();
        w.projects[0].forks[0].detached = true;
        let agent = |role: &str, exec: &str| BoxStat { group: "web".into(), label: "codex".into(), role: role.into(), exec: Some(exec.into()), ..Default::default() };
        w.boxes.push(agent("fork quota", "fl"));
        w.boxes.push(agent("loop", "pl"));
        let argv = |w: &World, exec: &str, kill: bool| {
            let b = w.boxes.iter().find(|b| b.exec.as_deref() == Some(exec)).unwrap();
            stop_commands(coop_box_stop(w, b).as_ref(), &[exec.to_string()], kill)
        };
        let words = |s: &str| vec![s.split(' ').map(String::from).collect::<Vec<_>>()];
        // A detached fork's dev server ends by its own id; its agent row stops the fork's loop.
        assert_eq!(argv(&w, "fq", false), words("coop stop fq"));
        assert_eq!(argv(&w, "fl", false), words("coop fork stop quota"));
        // The project's dev server, and any kill, go by id too.
        assert_eq!(argv(&w, "main", false), words("coop stop main"));
        assert_eq!(argv(&w, "fl", true), words("coop stop fl --kill"));
        // The project's loop stops through its own signal, with no coop command.
        assert_eq!(coop_box_stop(&w, &w.boxes[3]), Some(BoxStop::Loop));
        assert!(argv(&w, "pl", false).is_empty());
        // A fork that is not detached has no loop to stop: its boxes end by id.
        w.projects[0].forks[0].detached = false;
        assert_eq!(argv(&w, "fl", false), words("coop stop fl"));
        assert_eq!(argv(&w, "fq", false), words("coop stop fq"));
        // A box coop names no id for has no command.
        assert!(stop_commands(None, &[], false).is_empty());
    }

    #[test]
    fn a_preview_starts_only_in_a_folder_the_app_knows() {
        let w = world();
        assert_eq!(folder(&w, "web", None).as_deref(), Some("/web"));
        assert_eq!(folder(&w, "web", Some("quota")).as_deref(), Some("/forks/quota"));
        // A name the app does not know, even one that names a folder, starts nothing.
        assert_eq!(folder(&w, "web", Some("../quota")), None);
        assert_eq!(folder(&w, "web", Some("Quota")), None);
        assert_eq!(folder(&w, "api", None), None);
    }

    #[test]
    fn a_failed_start_shows_its_last_said_lines() {
        let lines: Vec<String> = ["Dev server", "", "> vite", "error when starting", "Cannot find module 'vite'", "  "].map(String::from).to_vec();
        assert_eq!(last_lines(&lines), ["> vite", "error when starting", "Cannot find module 'vite'"]);
        assert!(last_lines(&[]).is_empty());
    }

    #[test]
    fn a_failed_start_s_output_is_cleaned_and_clipped() {
        let long = "x".repeat(OUTPUT_CHARS + 50);
        let lines: Vec<String> = ["\u{1b}[31mAnswer yes to the secret files\u{1b}[0m\u{7}".to_string(), "bell\u{8}\u{0}here".to_string(), long].to_vec();
        let out = last_lines(&lines);
        assert_eq!(out[0], "Answer yes to the secret files");
        assert_eq!(out[1], "bellhere");
        assert_eq!(out[2].chars().count(), OUTPUT_CHARS + 1);
        assert!(out.iter().all(|l| !l.chars().any(char::is_control)));
        // What the server printed is output only: never the notice's title or sentence.
        let (title, said) = failed_words("atlas-api", Some("quota"), true);
        assert!(!title.contains(&out[0]) && !said.contains(&out[0]));
        assert_eq!((title.as_str(), said), ("fork quota's preview did not start", "Its dev server stopped. Its last output:"));
    }
}
