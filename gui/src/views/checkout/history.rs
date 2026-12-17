//! Discard history uses the existing checkout and its watcher. Opening it
//! leaves the diff scroll position, checked changes and draft in place.
use super::*;
use checkout::undo::Undo;
use std::time::SystemTime;

pub(super) struct Demo {
    pub files: DemoHunks,
    line: Option<usize>,
    at: SystemTime,
}

impl Demo {
    pub fn capture(r: &Review, selected: &Selection) -> Self {
        let mut files = HashMap::new();
        let mut line = None;
        for (&i, pick) in selected {
            let path = &r.snapshot.files[i].path;
            let hunks = &r.demo_hunks[path];
            if let Pick::Hunks { ids, .. } = pick {
                line = hunks[*ids.first().unwrap()].split_whitespace().nth(1).and_then(|s| s[1..].parse().ok());
            }
            files.insert(path.clone(), hunks.clone());
        }
        Self { files, line, at: SystemTime::now() }
    }
}

#[derive(Clone, PartialEq)]
pub(super) enum Target {
    Saved(Undo),
    Demo(usize),
}

impl Target {
    pub fn available(&self, shell: &Shell, r: &Review) -> bool {
        match self {
            Self::Saved(entry) => {
                shell.checkout_watch.as_ref().is_some_and(|w| w.dir == r.dir && w.history.iter().any(|u| u == entry && u.blocked.is_none()))
            }
            Self::Demo(i) => r
                .demo_undo
                .get(*i)
                .is_some_and(|entry| !r.demo_undo[i + 1..].iter().any(|later| later.files.keys().any(|p| entry.files.contains_key(p)))),
        }
    }

    pub fn count(&self, r: &Review) -> usize {
        match self {
            Self::Saved(entry) => entry.paths().len(),
            Self::Demo(i) => r.demo_undo[*i].files.len(),
        }
    }
}

pub(super) fn latest(shell: &Shell, r: &Review) -> Option<Target> {
    match shell.mode {
        Mode::Live => shell.checkout_watch.as_ref()?.history.first().filter(|u| u.blocked.is_none()).cloned().map(Target::Saved),
        Mode::Demo => r.demo_undo.len().checked_sub(1).map(Target::Demo),
    }
}

impl Shell {
    pub fn open_discard_history(&mut self, name: &str, cx: &mut Context<Self>) {
        self.open_checkout(name, cx);
        if let Some(r) = &mut self.checkout
            && r.project == name
        {
            r.show_history = true;
        }
    }

    pub fn close_discard_history(&mut self, cx: &mut Context<Self>) -> bool {
        if let Some(r) = &mut self.checkout
            && r.show_history
        {
            r.show_history = false;
            cx.notify();
            return true;
        }
        false
    }
}

pub(super) fn link(shell: &Shell, r: &Review, cx: &mut Context<Shell>) -> Option<gpui::Stateful<Div>> {
    if !r.show_history && r.demo_undo.is_empty() && shell.checkout_watch.as_ref().is_none_or(|w| w.history.is_empty()) {
        return None;
    }
    let color = if r.show_history { theme::cyan() } else { theme::muted() };
    Some(
        action("discard-history")
            .h(px(38.))
            .flex_none()
            .flex()
            .items_center()
            .gap(px(7.))
            .px(px(14.))
            .text_color(color)
            .text_size(px(12.))
            .font_weight(FontWeight::MEDIUM)
            .when(!r.snapshot.files.is_empty(), |d| d.border_t_1().border_color(theme::rule()))
            .hover(|s| s.text_color(theme::text()).bg(theme::white(0.035)))
            .child(icon("clock", 14., color))
            .child("Discard history")
            .on_click(cx.listener(|shell, _, _, cx| {
                if let Some(r) = &mut shell.checkout {
                    r.show_history = !r.show_history;
                    cx.notify();
                }
            })),
    )
}

pub(super) fn pane(shell: &Shell, r: &Review, cx: &mut Context<Shell>) -> Div {
    let watch = shell.checkout_watch.as_ref().filter(|w| w.full_history && w.history_loaded);
    let waiting = shell.mode == Mode::Live && watch.is_none();
    let count = watch.map_or(r.demo_undo.len(), |w| w.history.len());
    let header = div()
        .h(px(44.))
        .px(px(14.))
        .flex_none()
        .flex()
        .items_center()
        .gap(px(8.))
        .border_b_1()
        .border_color(theme::rule())
        .text_size(px(13.))
        .font_weight(FontWeight::SEMIBOLD)
        .child("Discard history")
        .when(!waiting, |d| d.child(num(count.to_string()).text_color(theme::muted())))
        .child(div().flex_1())
        .child(div().text_color(theme::muted()).text_size(px(12.)).font_weight(FontWeight::NORMAL).child("Kept for 7 days"))
        .child(icon_button("close-discards", "x", "Close discard history").on_click(cx.listener(|shell, _, _, cx| {
            shell.close_discard_history(cx);
        })));
    let pane = div().flex_1().min_w_0().flex().flex_col().child(header);
    if count == 0 {
        return pane.child(if waiting {
            empty_state("", "Reading discards…", "")
        } else {
            empty_state("clock", "No recent discards", "")
        });
    }
    pane.child(
        uniform_list(
            "discard-list",
            count,
            cx.processor(|shell: &mut Shell, range: std::ops::Range<usize>, _, cx| {
                let Some(r) = &shell.checkout else { return Vec::new() };
                range
                    .filter_map(|i| {
                        let (target, paths, line, time, reason) = match shell.mode {
                            Mode::Live => {
                                let u = shell.checkout_watch.as_ref()?.history.get(i)?;
                                (Target::Saved(u.clone()), u.paths().collect::<Vec<_>>(), u.hunk(), u.time(), u.blocked.clone())
                            }
                            Mode::Demo => {
                                let n = r.demo_undo.len().checked_sub(i + 1)?;
                                let u = &r.demo_undo[n];
                                let target = Target::Demo(n);
                                let reason = (!target.available(shell, r)).then(|| "Restore the newer discard first".to_owned());
                                (target, u.files.keys().map(String::as_str).collect(), u.line, u.at, reason)
                            }
                        };
                        let kind = match line {
                            Some(0) => "Hunk".into(),
                            Some(n) => format!("Hunk · Line {n}"),
                            None if paths.len() == 1 => "File".into(),
                            None => format!("{} files", paths.len()),
                        };
                        let title = if paths.len() == 1 { paths[0].to_owned() } else { paths.join(", ") };
                        let mut row = div()
                            .id(("discard", i))
                            .w_full()
                            .h(px(60.))
                            .px(px(16.))
                            .flex()
                            .items_center()
                            .gap(px(12.))
                            .border_b_1()
                            .border_color(theme::rule())
                            .hover(|s| s.bg(theme::white(0.025)))
                            .child(icon(if line.is_some() { "diff" } else { "file" }, 15., theme::muted()))
                            .child(
                                div()
                                    .min_w_0()
                                    .flex_1()
                                    .flex()
                                    .flex_col()
                                    .gap(px(3.))
                                    .child(div().text_size(px(13.)).font_weight(FontWeight::MEDIUM).clipped(title))
                                    .child(
                                        div()
                                            .text_size(px(12.))
                                            .text_color(theme::muted())
                                            .clipped(format!("{kind}  ·  {}", crate::model::weekday_time(time))),
                                    ),
                            );
                        if let Some(text) = reason {
                            row = row.child(div().min_w_0().text_size(px(12.)).text_color(theme::muted()).clipped(text));
                            if let Target::Saved(u) = target {
                                row = row.child(
                                    icon_button(("show-discard", i), "folder", "Show backup in Finder")
                                        .on_click(cx.listener(move |_, _, _, cx| cx.reveal_path(u.backup()))),
                                );
                            }
                        } else if r.loading || shell.op_running() || shell.pulling.contains(&r.project) {
                            row = row.child(idle_button(("restore", i), "Restore", "Wait for Git to finish."));
                        } else {
                            row = row.child(
                                button(("restore", i), "Restore", false)
                                    .on_click(cx.listener(move |shell, _, _, cx| shell.write_checkout(Edit::Restore(target.clone()), cx))),
                            );
                        }
                        Some(row)
                    })
                    .collect::<Vec<_>>()
            }),
        )
        .w_full()
        .flex_1()
        .min_h_0(),
    )
}
