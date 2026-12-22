//! A project's secrets: the list on the Network page, and the form that saves a value.
//!
//! The value a person types here goes to one place only: the standard input of `coop
//! __desktop-secrets save`. It is never in a `TextInput`, a draft, the undo history, the clipboard,
//! a search index, diagnostics, a command's arguments or a picture. Everything else the form shows
//! is coop's own review of the project (`secrets` in `coop status --json`); an agent's reason is the
//! one piece of agent text, drawn as a plain labelled line under coop's facts.

use std::io::Write;
use std::path::Path;
use std::process::{Command, Stdio};

use gpui::{Context, Div, FocusHandle, FontWeight, KeyDownEvent, div, prelude::*, px};

use crate::live;
use crate::model::*;
use crate::theme;
use crate::ui::*;

/// Counts the form's openings.
static OPENED: std::sync::atomic::AtomicU64 = std::sync::atomic::AtomicU64::new(0);

/// The most coop's store takes for one value.
const VALUE_LIMIT: usize = 32 << 10;
/// How many bullets the field draws at most; the count beside it says the rest.
const BULLETS: usize = 40;

/// The typed value. It has no `Clone`, `Debug` or `Display`, its buffer never grows (so no copy is
/// left behind by a reallocation), and it is overwritten when dropped.
pub struct SecretValue(Vec<u8>);

impl SecretValue {
    fn new() -> Self {
        SecretValue(Vec::with_capacity(VALUE_LIMIT + 4))
    }

    /// Adds text, or nothing at all when it would pass the limit.
    fn push(&mut self, text: &str) -> bool {
        if self.0.len() + text.len() > VALUE_LIMIT {
            return false;
        }
        self.0.extend_from_slice(text.as_bytes());
        true
    }

    /// Removes the last character, and overwrites the bytes it held.
    fn pop(&mut self) {
        while let Some(last) = self.0.last_mut() {
            let byte = *last;
            wipe(std::slice::from_mut(last));
            self.0.pop();
            if byte & 0xC0 != 0x80 {
                break;
            }
        }
    }

    fn clear(&mut self) {
        wipe(&mut self.0);
        self.0.clear();
    }

    fn is_empty(&self) -> bool {
        self.0.is_empty()
    }

    /// Characters typed, for the count beside the field.
    fn chars(&self) -> usize {
        self.0.iter().filter(|b| **b & 0xC0 != 0x80).count()
    }
}

impl Drop for SecretValue {
    fn drop(&mut self) {
        wipe(&mut self.0);
    }
}

/// Overwrites bytes in a way the compiler may not drop as a dead store.
fn wipe(bytes: &mut [u8]) {
    for byte in bytes.iter_mut() {
        // SAFETY: `byte` is a valid, exclusive reference to one initialized byte.
        unsafe { std::ptr::write_volatile(byte, 0) };
    }
}

/// The open form: which secret of which project, what the person picked, and the typed value.
pub struct SecretForm {
    pub project: String,
    pub dir: String,
    pub name: String,
    /// coop's digest of the entry as the form shows it. A save names it, so coop refuses a save
    /// made against a request that changed since.
    pub digest: String,
    /// The hosts the person ticked. None is ticked for them.
    pub picked: Vec<String>,
    value: SecretValue,
    pub focus: FocusHandle,
    pub busy: bool,
    /// coop's own sentence for a refused save.
    pub error: Option<String>,
    /// Which opening of the form this is, so a save's late answer never lands on a later one.
    opened: u64,
}

/// The open form that lists a new secret in a project.
pub struct SecretAdd {
    pub project: String,
    pub dir: String,
    pub busy: bool,
    pub error: Option<String>,
    /// One request on each row: its method and the field its URL is typed in.
    pub rows: Vec<(&'static str, gpui::Entity<crate::input::TextInput>)>,
    /// The row whose method menu is open.
    pub picking: usize,
}

/// The field one request's URL is typed in.
fn request_field(cx: &mut Context<Shell>) -> gpui::Entity<crate::input::TextInput> {
    let field = cx.new(|cx| crate::input::TextInput::new("https://api.github.com/repos/acme/app/**", cx));
    // The panel follows what is typed: the last row with text gets an empty one after it.
    cx.observe(&field, |_, _, cx| cx.notify()).detach();
    field
}

/// The methods a request line can name, as coop's parser reads them.
pub const METHODS: [&str; 8] = ["GET", "HEAD", "POST", "PUT", "PATCH", "DELETE", "OPTIONS", "ANY"];
const METHOD_MENU: &str = "secret-method";

/// Runs `coop __desktop-secrets list` in the project's folder: Ok when the project file now lists
/// the secret, or coop's own sentence for why it does not. No value is involved.
fn list_in_project(program: &Path, dir: &str, name: &str, requests: &[String]) -> Result<(), String> {
    const FAILED: &str = "co:op could not add the secret. Nothing was written.";
    let out = Command::new(program)
        .args(["__desktop-secrets", "list", name])
        .args(requests)
        .current_dir(dir)
        .env("PATH", live::child_path())
        .env("NO_COLOR", "1")
        .stdin(Stdio::null())
        .stderr(Stdio::null())
        .output()
        .map_err(|_| FAILED.to_string())?;
    listed(&out.stdout, "listed").map_err(|why| why.unwrap_or_else(|| FAILED.to_string()))
}

/// Runs `coop __desktop-secrets unlist` in the project's folder: Ok when the project file no longer
/// lists the secret, or coop's own sentence for why it still does.
fn unlist_in_project(program: &Path, dir: &str, name: &str) -> Result<(), String> {
    const FAILED: &str = "co:op could not take the secret off the project. Nothing was written.";
    let out = Command::new(program)
        .args(["__desktop-secrets", "unlist", name])
        .current_dir(dir)
        .env("PATH", live::child_path())
        .env("NO_COLOR", "1")
        .stdin(Stdio::null())
        .stderr(Stdio::null())
        .output()
        .map_err(|_| FAILED.to_string())?;
    listed(&out.stdout, "unlisted").map_err(|why| why.unwrap_or_else(|| FAILED.to_string()))
}

/// coop's answer to a change of the list, done being the field it sets: done, its own sentence for
/// a refusal, or nothing readable.
fn listed(answer: &[u8], done: &str) -> Result<(), Option<String>> {
    let answer: serde_json::Value = serde_json::from_slice(answer).map_err(|_| None)?;
    match (answer[done].as_bool(), answer["error"].as_str()) {
        (Some(true), _) => Ok(()),
        // coop's sentence can quote the project file, which an agent can write: bounded, plain text.
        (_, Some(why)) if !why.is_empty() => Err(Some(why.chars().take(300).collect())),
        _ => Err(None),
    }
}

/// How a save ended, from coop's JSON answer alone.
pub enum Saved {
    Done { replaced: bool },
    /// The request changed since the form opened: nothing was saved.
    Changed,
    Refused(String),
}

/// Runs `coop __desktop-secrets save` in the project's folder with the value on its standard input.
/// The child gets a session of its own, so it has no terminal: coop refuses the command to anyone
/// who could have typed it in a shell. The value is in no argument and no environment variable.
fn save(program: &Path, dir: &str, name: &str, digest: &str, hosts: &[String], value: SecretValue) -> Saved {
    use std::os::unix::process::CommandExt;
    const FAILED: &str = "co:op could not save the value. Nothing was saved.";
    let mut command = Command::new(program);
    command
        .args(["__desktop-secrets", "save", name, digest])
        .args(hosts)
        .current_dir(dir)
        .env("PATH", live::child_path())
        .env("NO_COLOR", "1")
        .stdin(Stdio::piped())
        .stdout(Stdio::piped())
        .stderr(Stdio::null());
    // SAFETY: only setsid runs between fork and exec, and it is async-signal-safe.
    unsafe {
        command.pre_exec(|| {
            libc::setsid();
            Ok(())
        });
    }
    let Ok(mut child) = command.spawn() else { return Saved::Refused(FAILED.into()) };
    // No trailing newline: coop refuses a value with a line break.
    let wrote = child.stdin.take().is_some_and(|mut pipe| pipe.write_all(&value.0).is_ok());
    drop(value);
    let Ok(out) = child.wait_with_output() else { return Saved::Refused(FAILED.into()) };
    let answer: serde_json::Value = serde_json::from_slice(&out.stdout).unwrap_or_default();
    let flag = |key: &str| answer.get(key).and_then(serde_json::Value::as_bool).unwrap_or(false);
    match () {
        _ if wrote && out.status.success() && flag("saved") => Saved::Done { replaced: flag("replaced") },
        _ if flag("changed") => Saved::Changed,
        _ => Saved::Refused(answer.get("error").and_then(serde_json::Value::as_str).filter(|e| !e.is_empty()).unwrap_or(FAILED).to_string()),
    }
}

/// Runs a coop command that takes no value, in the project's folder: whether it succeeded.
fn coop(program: &Path, dir: &str, args: &[&str]) -> bool {
    Command::new(program)
        .args(args)
        .current_dir(dir)
        .env("PATH", live::child_path())
        .env("NO_COLOR", "1")
        .stdin(Stdio::null())
        .stdout(Stdio::null())
        .stderr(Stdio::null())
        .status()
        .is_ok_and(|s| s.success())
}

fn entry_of<'a>(w: &'a World, project: &str, name: &str) -> Option<(&'a SecretEntry, Option<&'a SecretAsk>)> {
    let secrets = w.project(project)?.secrets.as_ref()?;
    let entry = secrets.entries.iter().find(|e| e.name == name)?;
    Some((entry, secrets.asks.iter().find(|a| a.name == name)))
}

/// A secret's state in two words, and its colour.
fn state(entry: &SecretEntry) -> (&'static str, gpui::Hsla) {
    match (entry.saved, entry.covered, entry.approved) {
        (false, _, _) if entry.optional => ("No value (optional)", theme::muted()),
        (false, _, _) => ("Needs a value", theme::attention()),
        (true, false, _) => ("Saved for other sites", theme::attention()),
        (true, true, false) => ("Saved, waits for approval", theme::attention()),
        (true, true, true) => ("Ready", theme::success()),
    }
}

/// Every host the form offers: what the project's lines need, then what the value is saved for now.
fn offered(entry: &SecretEntry) -> Vec<&String> {
    let mut hosts: Vec<&String> = entry.hosts.iter().collect();
    hosts.extend(entry.saved_hosts.iter().filter(|h| !entry.hosts.contains(h)));
    hosts
}

fn label(text: &'static str) -> Div {
    div().type_sm().font_weight(FontWeight::MEDIUM).text_color(theme::muted()).child(text)
}

fn code(text: impl Into<gpui::SharedString>) -> Div {
    mono(text).type_base().text_color(theme::text())
}

/// The Secrets panel of the Network page: one row per name the selected project lists.
pub fn section(shell: &Shell, w: &World, cx: &mut Context<Shell>) -> Option<Div> {
    let project = w.project(shell.scope.project.as_deref()?)?;
    let adding = shell.secret_add.as_ref().filter(|a| a.project == project.name);
    let at = project.name.clone();
    let head = panel_head(
        "Secrets",
        div()
            .flex()
            .items_center()
            .gap(px(theme::SPACE_12))
            .when(adding.is_none(), |d| {
                d.child(
                    ButtonSize::SMALL
                        .button("secret-add", "Add", false)
                        .tooltip(tip("Lists a new secret in this project’s .agent/project.yaml. You approve the change and type its value after."))
                        .on_click(cx.listener(move |this, _, window, cx| this.open_secret_add(&at, window, cx))),
                )
            }),
    );
    let Some(secrets) = project.secrets.as_ref().filter(|s| !s.entries.is_empty()) else {
        // A project with none still shows where its secrets would be.
        return Some(
            panel()
                .flex_none()
                .flex()
                .flex_col()
                .child(head)
                .child(div().px(px(theme::SPACE_16)).py(px(theme::SPACE_12)).type_base().text_color(theme::muted()).child(format!("{} lists no secrets yet.", project.name))),
        );
    };
    let rows = secrets.entries.iter().enumerate().map(|(i, entry)| {
        let (words, color) = state(entry);
        let ask = secrets.asks.iter().find(|a| a.name == entry.name);
        let (at, name) = (project.name.clone(), entry.name.clone());
        let open = ButtonSize::SMALL
            .button(("secret-open", i), if entry.saved { "Replace" } else { "Add the value" }, !entry.usable())
            .tooltip(tip("Opens the form where you type the value. No agent sees it."))
            .on_click(cx.listener(move |this, _, _, cx| this.open_secret(&at, &name, cx)));
        let (at, name) = (project.name.clone(), entry.name.clone());
        let armed = shell.secret_remove.as_ref() == Some(&(at.clone(), name.clone()));
        let remove = Some(if !entry.saved {
            // No value is kept for it: Remove takes the entry out of the project file.
            if armed {
                ButtonSize::SMALL
                    .button(("secret-remove", i), "Remove from the project", false)
                    .tooltip(tip("Takes this secret out of the project’s file. Runs can no longer ask for it."))
                    .on_click(cx.listener(move |this, _, _, cx| this.unlist_secret(&at, &name, cx)))
            } else {
                ButtonSize::SMALL
                    .button(("secret-remove", i), "Remove", false)
                    .tooltip(tip("Asks once more, then takes this secret out of the project’s file."))
                    .on_click(cx.listener(move |this, _, _, cx| {
                        this.secret_remove = Some((at.clone(), name.clone()));
                        cx.notify();
                    }))
            }
        } else {
            if armed {
                ButtonSize::SMALL
                    .button(("secret-remove", i), "Remove for every project", false)
                    .tooltip(tip("Deletes the saved value from this Mac. Every project that uses this name loses it. co:op cannot show or restore it."))
                    .on_click(cx.listener(move |this, _, _, cx| this.remove_secret(&at, &name, cx)))
            } else {
                ButtonSize::SMALL
                    .button(("secret-remove", i), "Remove", false)
                    .tooltip(tip("Asks once more, then deletes the saved value from this Mac."))
                    .on_click(cx.listener(move |this, _, _, cx| {
                        this.secret_remove = Some((at.clone(), name.clone()));
                        cx.notify();
                    }))
            }
        });
        let hosts = if entry.saved { &entry.saved_hosts } else { &entry.hosts };
        let shared = entry.others.len() + entry.other_approvals;
        div()
            .px(px(theme::SPACE_16))
            .py(px(theme::SPACE_8))
            .flex()
            .items_center()
            .gap(px(theme::SPACE_12))
            .when(i > 0, |d| d.border_t_1().border_color(theme::rule()))
            .child(
                div()
                    .flex_1()
                    .min_w_0()
                    .flex()
                    .flex_col()
                    .gap(px(theme::SPACE_2))
                    .child(div().flex().items_center().gap(px(theme::SPACE_8)).child(code(entry.name.clone())).child(chip(words, color)))
                    .child(
                        div()
                            .type_base()
                            .text_color(theme::muted())
                            .truncate()
                            .child(format!(
                                "{} {}{}",
                                if entry.saved { "Saved for" } else { "Asked for" },
                                hosts.join(", "),
                                match shared {
                                    0 => String::new(),
                                    1 => " · also approved in 1 other project".into(),
                                    n => format!(" · also approved in {n} other projects"),
                                }
                            )),
                    )
                    // The agent's own words, as a plain line under coop's facts.
                    .when_some(ask, |d, ask| d.child(div().type_base().text_color(theme::muted()).truncate().child(format!("An agent asks: {}", ask.reason)))),
            )
            .children(remove)
            .child(open)
    });
    Some(
        panel()
            .flex_none()
            .flex()
            .flex_col()
            .child(head)
            .children(rows),
    )
}

/// The form beside the Network page that lists a new secret in the project: its name and one row
/// per request it may be sent with.
pub fn add_panel(shell: &Shell, cx: &mut Context<Shell>) -> Option<Div> {
    let add = shell.secret_add.as_ref()?;
    let close = icon_button("close-secret-add", Glyph::Close, "Closes the form. Nothing is added.").on_click(cx.listener(|this, _, _, cx| this.close_secret_add(cx)));
    let part = |title: &'static str, body: Div| div().flex().flex_col().gap(px(theme::SPACE_6)).child(label(title)).child(body);
    let menu_open = shell.run_menu == Some(METHOD_MENU);
    let rows = div().flex().flex_col().gap(px(theme::SPACE_8)).children(add.rows.iter().enumerate().map(|(i, (method, url))| {
        let open = menu_open && add.picking == i;
        let pick = div()
            .relative()
            .flex_none()
            .child(
                ButtonSize::REGULAR
                    .chevron()
                    .button(("secret-method", i), *method, false)
                    .w(px(104.))
                    .when(open, |d| d.bg(theme::wash_control_hover()))
                    .tooltip(tip("The method this request uses. GET also covers HEAD, and ANY covers every method."))
                    .on_click(cx.listener(move |this, _, _, cx| {
                        let open = this.run_menu == Some(METHOD_MENU) && this.secret_add.as_ref().is_some_and(|a| a.picking == i);
                        if let Some(add) = this.secret_add.as_mut() {
                            add.picking = i;
                        }
                        this.run_menu = if open { None } else { Some(METHOD_MENU) };
                        cx.notify();
                    })),
            )
            .when(open, |d| {
                let mut card = menu_card("menu-secret-method", 140., cx).top(gpui::relative(1.)).left_0().below_gap(4.);
                for (n, name) in METHODS.into_iter().enumerate() {
                    card = card.child(menu_row(("secret-method-choice", n), None, name.to_string(), None, name == *method).on_click(cx.listener(move |this, _, _, cx| {
                        if let Some(row) = this.secret_add.as_mut().and_then(|a| a.rows.get_mut(i)) {
                            row.0 = name;
                        }
                        this.run_menu = None;
                        cx.notify();
                    })));
                }
                d.child(gpui::deferred(card))
            });
        let drop = (i + 1 < add.rows.len()).then(|| {
            icon_button(("secret-row-drop", i), Glyph::Close, "Takes this request off the list.").on_click(cx.listener(move |this, _, _, cx| {
                if let Some(add) = this.secret_add.as_mut().filter(|a| a.rows.len() > 1 && i < a.rows.len()) {
                    add.rows.remove(i);
                }
                this.run_menu = None;
                cx.notify();
            }))
        });
        div().flex().items_center().gap(px(theme::SPACE_8)).child(pick).child(div().flex_1().min_w_0().child(url.clone())).children(drop)
    }));
    let body = div()
        .id("secret-add-body")
        .flex_1()
        .min_h_0()
        .overflow_y_scroll()
        .px(px(theme::SPACE_20))
        .py(px(theme::SPACE_20))
        .flex()
        .flex_col()
        .gap(px(theme::SPACE_16))
        .child(part("Name", div().child(shell.secret_name.clone())))
        .child(
            part("Its value may be sent only with these requests", rows)
                .child(div().type_sm().text_color(theme::muted()).child("An https URL. * stands for one path segment, ** for every path below. Any query string matches.")),
        )
        .when_some(add.error.clone(), |d, error| d.child(notice(Tone::Warn, "Not added", error)))
        .scrolled(&shell.scroll("secret-add-body"));
    let save = match add.busy {
        true => ButtonSize::LARGE.busy("secret-add-save", "Adding…"),
        false => ButtonSize::LARGE
            .button("secret-add-save", "Add and review", true)
            .tooltip(tip("Writes the entry to the project’s file, then opens the access request for your approval."))
            .on_click(cx.listener(|this, _, _, cx| this.save_secret_add(cx))),
    };
    let foot = div()
        .flex_none()
        .px(px(theme::SPACE_20))
        .py(px(theme::SPACE_16))
        .flex()
        .items_center()
        .gap(px(theme::SPACE_8))
        .border_t_1()
        .border_color(theme::rule())
        .child(div().flex_1())
        .child(ButtonSize::LARGE.button("secret-add-cancel", "Cancel", false).on_click(cx.listener(|this, _, _, cx| this.close_secret_add(cx))))
        .child(save);
    Some(super::network::review_frame(("New", theme::muted()), add.project.clone(), None, close, "Add a secret".to_string(), body, Some(foot)))
}

/// The form beside the Network page that saves one secret's value.
pub fn form_panel(shell: &Shell, w: &World, cx: &mut Context<Shell>) -> Option<Div> {
    let form = shell.secret_form.as_ref()?;
    let close = icon_button("close-secret", Glyph::Close, "Closes the form. Nothing is saved.").on_click(cx.listener(|this, _, _, cx| this.close_secret(cx)));
    let headline = format!("Save a value for {}", form.name);
    let Some((entry, ask)) = entry_of(w, &form.project, &form.name) else {
        let gone = div().p(px(theme::SPACE_20)).child(notice(Tone::Warn, "The project no longer lists this secret", "Its project file changed. Nothing was saved."));
        return Some(super::network::review_frame(("Closed", theme::muted()), form.project.clone(), None, close, headline, gone, None));
    };
    let current = entry.digest == form.digest;
    let part = |title: &'static str, body: Div| div().flex().flex_col().gap(px(theme::SPACE_6)).child(label(title)).child(body);
    let lines = div().flex().flex_col().gap(px(theme::SPACE_2)).children(entry.lines.iter().map(|l| code(l.clone())));
    let hosts = div().flex().flex_col().gap(px(theme::SPACE_6)).children(offered(entry).into_iter().enumerate().map(|(i, host)| {
        let on = form.picked.contains(host);
        let pick = host.clone();
        let wide = host.strip_prefix("*.").map(|under| format!("Every name under {under}, whoever runs it"));
        div()
            .flex()
            .flex_col()
            .gap(px(theme::SPACE_2))
            .child(checkbox_if(("secret-host", i), "", on, current && !form.busy, "The request changed. Show the new request first.").child(code(host.clone())).on_click(cx.listener(
                move |this, _, _, cx| {
                    if let Some(form) = this.secret_form.as_mut() {
                        match form.picked.iter().position(|h| *h == pick) {
                            Some(at) => drop(form.picked.remove(at)),
                            None => form.picked.push(pick.clone()),
                        }
                        cx.notify();
                    }
                },
            )))
            .children(wide.map(|text| div().pl(px(theme::SPACE_24)).type_sm().text_color(theme::attention()).child(text)))
    }));
    let typed = form.value.chars();
    let field = div()
        .id("secret-value")
        .key_context("SecretInput")
        .track_focus(&form.focus)
        .h(px(36.))
        .px(px(theme::SPACE_12))
        .flex()
        .items_center()
        .gap(px(theme::SPACE_8))
        .rounded(px(theme::RADIUS_8))
        .bg(theme::inset())
        .border_1()
        .border_color(theme::border_field())
        .focus(|s| s.border_color(theme::amber()))
        .cursor_text()
        .on_click(cx.listener(|this, _, window, cx| {
            if let Some(form) = &this.secret_form {
                window.focus(&form.focus, cx);
            }
            cx.notify();
        }))
        .on_key_down(cx.listener(|this, event: &KeyDownEvent, _, cx| this.secret_key(event, cx)))
        // Enter is the window's "open" key everywhere else: here it saves.
        .on_action(cx.listener(|this, _: &crate::OpenStep, _, cx| this.save_secret(cx)))
        .child(if typed == 0 {
            div().flex_1().type_md().text_color(theme::placeholder()).child("Click here, then type or paste the value")
        } else {
            div().flex_1().min_w_0().truncate().type_md().text_color(theme::text()).child("•".repeat(typed.min(BULLETS)))
        })
        .when(typed > 0, |d| d.child(div().flex_none().type_sm().text_color(theme::muted()).child(format!("{typed} characters"))));
    let others = (!entry.others.is_empty() || entry.other_approvals > 0).then(|| {
        let rows = entry.others.iter().map(|(path, lines)| {
            div()
                .flex()
                .flex_col()
                .gap(px(theme::SPACE_2))
                .child(div().type_base().text_color(theme::text()).child(crate::onboard::tilde(Path::new(path))))
                .children(lines.iter().map(|l| code(l.clone()).text_color(theme::muted())))
        });
        let unknown = (entry.other_approvals > 0).then(|| {
            let n = entry.other_approvals;
            div().type_base().text_color(theme::text()).child(format!("{n} more {} co:op approved in a folder it no longer lists", if n == 1 { "project" } else { "projects" }))
        });
        part(
            "Already approved for this name: these use the value at once, for the sites you tick",
            div().flex().flex_col().gap(px(theme::SPACE_8)).children(rows).children(unknown),
        )
    });
    let body = div()
        .id("secret-body")
        .flex_1()
        .min_h_0()
        .overflow_y_scroll()
        .px(px(theme::SPACE_20))
        .py(px(theme::SPACE_20))
        .flex()
        .flex_col()
        .gap(px(theme::SPACE_16))
        .when(!current, |d| {
            d.child(notice(Tone::Warn, "The request changed while this form was open", "Read it again before you save. What you ticked and typed is cleared.")).child(
                div().flex().child(
                    ButtonSize::LARGE.button("secret-reread", "Show the new request", true).on_click(cx.listener(|this, _, _, cx| this.reread_secret(cx))),
                ),
            )
        })
        .child(part("The project sends it only with these requests", lines))
        .when(entry.saved, |d| d.child(part("Saved now for", code(entry.saved_hosts.join(", ")))))
        .child(part("Save it for these sites (tick each one you trust with it)", hosts))
        .children(others)
        .child(part("Value", div().child(field)))
        .when(!entry.approved, |d| {
            d.child(div().type_base().text_color(theme::muted()).child("Saving does not approve the requests. Their approval stays a separate step under Needs you."))
        })
        .when_some(form.error.clone(), |d, error| d.child(notice(Tone::Warn, "Not saved", error)))
        // Last, and labelled: the only text here that an agent wrote.
        .when_some(ask, |d, ask| {
            let id = ask.id.clone();
            d.child(
                part("An agent’s reason, in its own words", div().type_base().text_color(theme::text()).child(ask.reason.clone())).child(
                    div().flex().child(
                        ButtonSize::SMALL
                            .button("secret-decline", "Decline the request", false)
                            .tooltip(tip("Tells the agent no. Nothing is saved, and it cannot ask for this secret again today."))
                            .on_click(cx.listener(move |this, _, _, cx| this.decline_secret(&id, cx))),
                    ),
                ),
            )
        })
        .scrolled(&shell.scroll("secret-body"));
    let why_not = match () {
        _ if !current => Some("The request changed. Show the new request first."),
        _ if form.picked.is_empty() => Some("Tick at least one site"),
        _ if form.value.is_empty() => Some("Type or paste the value"),
        _ => None,
    };
    let save = match (form.busy, why_not) {
        (true, _) => ButtonSize::LARGE.busy("secret-save", "Saving…"),
        (false, Some(why)) => ButtonSize::LARGE.idle("secret-save", "Save", why),
        (false, None) => ButtonSize::LARGE
            .button("secret-save", if entry.saved { "Replace the value" } else { "Save" }, true)
            .tooltip(tip("Saves the value on this Mac for the ticked sites. Agents get a stand-in and never the value."))
            .on_click(cx.listener(|this, _, _, cx| this.save_secret(cx))),
    };
    let foot = div()
        .flex_none()
        .px(px(theme::SPACE_20))
        .py(px(theme::SPACE_16))
        .flex()
        .items_center()
        .gap(px(theme::SPACE_8))
        .border_t_1()
        .border_color(theme::rule())
        .child(div().flex_1())
        .child(ButtonSize::LARGE.button("secret-cancel", "Cancel", false).on_click(cx.listener(|this, _, _, cx| this.close_secret(cx))))
        .child(save);
    let (words, color) = state(entry);
    Some(super::network::review_frame((words, color), form.project.clone(), None, close, headline, body, Some(foot)))
}

impl Shell {
    /// Opens the save form for one secret of a project, beside the Network page.
    pub fn open_secret(&mut self, project: &str, name: &str, cx: &mut Context<Self>) {
        let found = {
            let world = self.shared().world.lock().unwrap_or_else(|e| e.into_inner());
            world.project(project).and_then(|p| Some((p.path.clone(), entry_of(&world, project, name)?.0.digest.clone())))
        };
        let Some((dir, digest)) = found else {
            return self.warn("The project no longer lists this secret", cx);
        };
        self.clear_network_panel();
        self.page = Page::Network;
        self.set_scope(Some(project.to_string()), None, cx);
        self.secret_remove = None;
        self.secret_form = Some(SecretForm {
            project: project.to_string(),
            dir,
            name: name.to_string(),
            digest,
            picked: Vec::new(),
            value: SecretValue::new(),
            focus: cx.focus_handle(),
            busy: false,
            error: None,
            opened: OPENED.fetch_add(1, std::sync::atomic::Ordering::Relaxed),
        });
        cx.notify();
    }

    /// Opens the form that lists a new secret in a project, beside the Network page.
    pub fn open_secret_add(&mut self, project: &str, window: &mut gpui::Window, cx: &mut Context<Self>) {
        let dir = {
            let world = self.shared().world.lock().unwrap_or_else(|e| e.into_inner());
            world.project(project).map(|p| p.path.clone())
        };
        let Some(dir) = dir else { return };
        self.clear_network_panel();
        self.secret_remove = None;
        self.secret_name.update(cx, |i, cx| i.set_text("", cx));
        self.secret_add = Some(SecretAdd { project: project.to_string(), dir, busy: false, error: None, rows: vec![("GET", request_field(cx))], picking: 0 });
        let focus = gpui::Focusable::focus_handle(self.secret_name.read(cx), cx);
        window.focus(&focus, cx);
        cx.notify();
    }

    /// Keeps one empty request row at the end: typing in the last row adds the next one, and
    /// emptied rows above it go away. The row being typed in is never removed.
    pub fn secret_rows_follow(&mut self, window: &gpui::Window, cx: &mut Context<Self>) {
        let Some(add) = self.secret_add.as_ref().filter(|a| !a.busy) else { return };
        let filled: Vec<bool> = add.rows.iter().map(|(_, url)| !url.read(cx).text().trim().is_empty()).collect();
        let focused: Vec<bool> = add.rows.iter().map(|(_, url)| gpui::Focusable::focus_handle(url.read(cx), cx).is_focused(window)).collect();
        let last = filled.len().saturating_sub(1);
        let grow = filled.last() == Some(&true) && filled.len() < 64;
        let field = grow.then(|| request_field(cx));
        let Some(add) = self.secret_add.as_mut() else { return };
        let before = add.rows.len();
        let mut at = 0;
        add.rows.retain(|_| {
            let keep = at == last || filled[at] || focused[at];
            at += 1;
            keep
        });
        if let Some(field) = field {
            add.rows.push(("GET", field));
        }
        if add.rows.len() != before {
            add.picking = 0;
            if self.run_menu == Some(METHOD_MENU) {
                self.run_menu = None;
            }
            cx.notify();
        }
    }

    pub fn close_secret_add(&mut self, cx: &mut Context<Self>) {
        self.secret_add = None;
        if self.run_menu == Some(METHOD_MENU) {
            self.run_menu = None;
        }
        cx.notify();
    }

    /// Asks coop to list the secret in the project file. coop's parser decides what is allowed.
    /// Once it is listed, the project's access request opens for the person's approval.
    pub fn save_secret_add(&mut self, cx: &mut Context<Self>) {
        let name = self.secret_name.read(cx).text().trim().to_string();
        let requests: Vec<String> = self.secret_add.iter().flat_map(|a| a.rows.iter()).map(|(method, url)| (method, url.read(cx).text().trim().to_string())).filter(|(_, url)| !url.is_empty()).map(|(method, url)| format!("{method} {url}")).collect();
        let demo = self.mode == Mode::Demo;
        let Some(add) = self.secret_add.as_mut().filter(|a| !a.busy) else { return };
        if name.is_empty() || requests.is_empty() {
            add.error = Some("Give the secret a name and at least one request URL, such as https://api.github.com/repos/acme/app/**".to_string());
            return cx.notify();
        }
        if demo {
            self.secret_add = None;
            return self.say("The demo adds nothing", cx);
        }
        add.busy = true;
        add.error = None;
        let (dir, project) = (add.dir.clone(), add.project.clone());
        cx.spawn(async move |this, cx| {
            let said = name.clone();
            let done = cx
                .background_executor()
                .spawn(async move {
                    let done = list_in_project(&live::find("coop"), &dir, &name, &requests);
                    live::refresh_now(&dir);
                    done
                })
                .await;
            let _ = this.update(cx, |this, cx| match done {
                Ok(()) => {
                    this.secret_add = None;
                    this.say(format!("{said} is listed. Approve the access, then add its value"), cx);
                    this.open_approval(&project, cx);
                }
                Err(why) => {
                    if let Some(add) = this.secret_add.as_mut() {
                        add.busy = false;
                        add.error = Some(why);
                    }
                    cx.notify();
                }
            });
        })
        .detach();
        cx.notify();
    }

    pub fn close_secret(&mut self, cx: &mut Context<Self>) {
        self.secret_form = None;
        cx.notify();
    }

    /// The request changed under the form: take coop's new entry, and start the answer over.
    fn reread_secret(&mut self, cx: &mut Context<Self>) {
        let Some((project, name)) = self.secret_form.as_ref().map(|f| (f.project.clone(), f.name.clone())) else { return };
        let digest = {
            let world = self.shared().world.lock().unwrap_or_else(|e| e.into_inner());
            entry_of(&world, &project, &name).map(|(e, _)| e.digest.clone())
        };
        if let (Some(form), Some(digest)) = (self.secret_form.as_mut(), digest) {
            form.digest = digest;
            form.picked.clear();
            form.value.clear();
            form.error = None;
        }
        cx.notify();
    }

    /// A key in the value field. The field takes typed characters, a paste, Backspace and
    /// Command-Backspace. It has no selection, no copy, no cut and no undo.
    fn secret_key(&mut self, event: &KeyDownEvent, cx: &mut Context<Self>) {
        let Some(form) = self.secret_form.as_mut().filter(|f| !f.busy) else { return };
        let key = &event.keystroke;
        let mods = key.modifiers;
        let fits = match key.key.as_str() {
            "backspace" if mods.platform => {
                form.value.clear();
                true
            }
            "backspace" => {
                form.value.pop();
                true
            }
            "v" if mods.platform && !mods.control && !mods.alt => match cx.read_from_clipboard().and_then(|item| item.text()) {
                Some(mut text) => {
                    let fits = form.value.push(text.trim_end_matches(['\r', '\n']));
                    // SAFETY: zero bytes are valid UTF-8, and the string is dropped right after.
                    wipe(unsafe { text.as_bytes_mut() });
                    fits
                }
                None => true,
            },
            _ if mods.platform || mods.control => return,
            _ => match &key.key_char {
                Some(typed) if !typed.chars().any(char::is_control) => form.value.push(typed),
                _ => return,
            },
        };
        form.error = (!fits).then(|| "A value can be 32 KiB at most. Nothing was added.".to_string());
        cx.stop_propagation();
        cx.notify();
    }

    /// Sends the typed value to coop, which checks it against the request the form showed.
    pub fn save_secret(&mut self, cx: &mut Context<Self>) {
        let Some(form) = self.secret_form.as_mut().filter(|f| !f.busy && !f.picked.is_empty() && !f.value.is_empty()) else { return };
        if self.mode == Mode::Demo {
            self.secret_form = None;
            return self.say("The demo saves nothing", cx);
        }
        form.busy = true;
        form.error = None;
        let value = std::mem::replace(&mut form.value, SecretValue::new());
        let (dir, name, digest, hosts, opened) = (form.dir.clone(), form.name.clone(), form.digest.clone(), form.picked.clone(), form.opened);
        cx.spawn(async move |this, cx| {
            let said = name.clone();
            let saved = cx
                .background_executor()
                .spawn(async move {
                    let saved = save(&live::find("coop"), &dir, &name, &digest, &hosts, value);
                    live::refresh_now(&dir);
                    saved
                })
                .await;
            let _ = this.update(cx, |this, cx| {
                // The form the answer belongs to may have been closed or opened for another secret.
                let mine = this.secret_form.as_ref().is_some_and(|f| f.opened == opened);
                match saved {
                    Saved::Done { replaced } => {
                        if mine {
                            this.secret_form = None;
                        }
                        this.say(format!("{} {said}", if replaced { "Replaced" } else { "Saved" }), cx);
                    }
                    Saved::Changed | Saved::Refused(_) if !mine => {}
                    Saved::Changed => {
                        this.reread_secret(cx);
                        if let Some(form) = this.secret_form.as_mut() {
                            form.busy = false;
                            form.error = Some("The request changed while you typed. Nothing was saved. Read it again, then tick and type once more.".into());
                        }
                    }
                    Saved::Refused(why) => {
                        if let Some(form) = this.secret_form.as_mut() {
                            form.busy = false;
                            form.error = Some(why);
                        }
                    }
                }
                cx.notify();
            });
        })
        .detach();
        cx.notify();
    }

    /// Takes a secret with no saved value out of the project file. coop decides and writes.
    pub fn unlist_secret(&mut self, project: &str, name: &str, cx: &mut Context<Self>) {
        self.secret_remove = None;
        let Some(dir) = self.project_path(project) else { return };
        if self.mode == Mode::Demo {
            return self.say("The demo removes nothing", cx);
        }
        let name = name.to_string();
        cx.spawn(async move |this, cx| {
            let said = name.clone();
            let done = cx
                .background_executor()
                .spawn(async move {
                    let done = unlist_in_project(&live::find("coop"), &dir, &name);
                    live::refresh_now(&dir);
                    done
                })
                .await;
            let _ = this.update(cx, |this, cx| match done {
                Ok(()) => this.say(format!("{said} is off the project’s list"), cx),
                Err(why) => this.warn(why, cx),
            });
        })
        .detach();
        cx.notify();
    }

    /// Deletes a saved value from this Mac, for every project that uses the name.
    fn remove_secret(&mut self, project: &str, name: &str, cx: &mut Context<Self>) {
        self.secret_remove = None;
        let Some(dir) = self.project_path(project) else { return };
        if self.mode == Mode::Demo {
            return self.say("The demo removes nothing", cx);
        }
        let name = name.to_string();
        cx.spawn(async move |this, cx| {
            let said = name.clone();
            let done = cx
                .background_executor()
                .spawn(async move {
                    let done = coop(&live::find("coop"), &dir, &["secrets", "rm", &name, "--yes"]);
                    live::refresh_now(&dir);
                    done
                })
                .await;
            let _ = this.update(cx, |this, cx| match done {
                true => this.say(format!("Removed {said}"), cx),
                false => this.warn(format!("co:op could not remove {said}"), cx),
            });
        })
        .detach();
        cx.notify();
    }

    /// Declines an agent's request for a secret. Nothing is saved.
    fn decline_secret(&mut self, id: &str, cx: &mut Context<Self>) {
        let Some(dir) = self.secret_form.take().map(|f| f.dir) else { return };
        if self.mode == Mode::Demo {
            return self.say("The demo declines nothing", cx);
        }
        let id = id.to_string();
        cx.spawn(async move |this, cx| {
            let done = cx
                .background_executor()
                .spawn(async move {
                    let done = coop(&live::find("coop"), &dir, &["__desktop-secrets", "decline", &id]);
                    live::refresh_now(&dir);
                    done
                })
                .await;
            let _ = this.update(cx, |this, cx| match done {
                true => this.say("Declined. Nothing was saved", cx),
                false => this.warn("co:op could not decline the request", cx),
            });
        })
        .detach();
        cx.notify();
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn a_listing_is_done_only_when_coop_says_so() {
        assert_eq!(listed(br#"{"listed":true}"#, "listed"), Ok(()));
        assert_eq!(listed(br#"{"error":"The project already lists a secret by this name."}"#, "listed"), Err(Some("The project already lists a secret by this name.".to_string())));
        assert_eq!(listed(br#"{"listed":false}"#, "listed"), Err(None));
        assert_eq!(listed(b"", "listed"), Err(None));
        assert_eq!(listed(b"listed", "listed"), Err(None));
        assert_eq!(listed(br#"{"unlisted":true}"#, "unlisted"), Ok(()));
        assert_eq!(listed(br#"{"listed":true}"#, "unlisted"), Err(None));
    }

    #[test]
    fn a_typed_value_is_bounded_and_wiped() {
        let mut value = SecretValue::new();
        let room = value.0.capacity();
        assert!(value.push("pä"));
        assert_eq!(value.chars(), 2);
        value.pop();
        assert_eq!((value.chars(), value.0.as_slice()), (1, b"p".as_slice()));
        // The removed character's two bytes are overwritten, not only cut off.
        // SAFETY: the buffer keeps its capacity, and both bytes were initialized by the push.
        assert_eq!(unsafe { std::slice::from_raw_parts(value.0.as_ptr().add(1), 2) }, [0, 0]);
        // One byte too many adds nothing, and the buffer never moves.
        assert!(!value.push(&"x".repeat(VALUE_LIMIT)));
        assert!(value.push(&"x".repeat(VALUE_LIMIT - 1)));
        assert_eq!((value.0.len(), value.0.capacity()), (VALUE_LIMIT, room));
        let at = value.0.as_ptr();
        value.clear();
        assert!(value.is_empty());
        // SAFETY: the buffer is still allocated with this capacity; clear only reset its length.
        assert!(unsafe { std::slice::from_raw_parts(at, VALUE_LIMIT) }.iter().all(|b| *b == 0));
    }

    #[test]
    fn a_secret_s_state_says_what_the_person_still_has_to_do() {
        let entry = |saved, covered, approved, optional| SecretEntry { saved, covered, approved, optional, ..Default::default() };
        assert_eq!(state(&entry(false, false, false, false)).0, "Needs a value");
        assert_eq!(state(&entry(false, false, false, true)).0, "No value (optional)");
        assert_eq!(state(&entry(true, false, true, false)).0, "Saved for other sites");
        assert_eq!(state(&entry(true, true, false, false)).0, "Saved, waits for approval");
        assert_eq!(state(&entry(true, true, true, false)).0, "Ready");
    }

    #[test]
    fn the_form_offers_asked_hosts_then_saved_ones_once() {
        let entry = SecretEntry { hosts: vec!["api.x.dev".into()], saved_hosts: vec!["api.x.dev".into(), "x.dev".into()], ..Default::default() };
        assert_eq!(offered(&entry), [&"api.x.dev".to_string(), &"x.dev".to_string()]);
    }
}
