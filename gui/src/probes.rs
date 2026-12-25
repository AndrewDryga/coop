//! Explicit live GUI probes for disposable projects. These perform real operations.

use super::*;

/// Comments on a real project's newest commit that closed a task and sends
/// the comment, which runs `coop tasks add` there. Meant for a throwaway
/// project.
pub(super) async fn comment_for_real(window: WindowHandle<Shell>, text: String, cx: &mut gpui::AsyncApp) -> bool {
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
    println!("FAIL  co:op did not add the task within 10 seconds");
    false
}

/// Signs and pushes a real project's branch through the window: wait for its
/// commits to show, ask, confirm, wait, and print what was printed. Meant for
/// a throwaway project whose remote is a folder on this Mac, because the
/// commits do get pushed.
pub(super) async fn push_for_real(window: WindowHandle<Shell>, cx: &mut gpui::AsyncApp) -> bool {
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
pub(super) async fn answer_for_real(window: WindowHandle<Shell>, answer: String, cx: &mut gpui::AsyncApp) -> bool {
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
    println!("FAIL  co:op did not answer within 10 seconds");
    false
}

/// Has a real project's first todo task worked in the project folder by its conversation's
/// agent, through the window, and prints what was said. Meant for a throwaway project: it makes
/// a model call and the agent commits there.
pub(super) async fn work_for_real(window: WindowHandle<Shell>, cx: &mut gpui::AsyncApp) -> bool {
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

/// Setup opens the review on folded groups. Use the same two actions in the
/// simulated window and the live probe before checking the displayed diff.
pub(super) fn open_first_setup_file(shell: &mut Shell, cx: &mut gpui::Context<Shell>) -> Option<()> {
    let setup = shell.setup.as_ref().filter(|s| s.reviewing)?;
    let (purpose, files) = setup.plan.as_ref()?.groups().into_iter().next()?;
    let path = files.first()?.path.clone();
    if !setup.unfolded.contains(&purpose) {
        shell.setup_toggle_group(purpose, cx);
    }
    if !shell.setup.as_ref()?.unfolded.contains(&purpose) {
        return None;
    }
    shell.setup_show_file(&path, cx);
    Some(())
}

/// Sets a real folder up the way the setup page does: opens it, reads coop's plan and
/// readiness, looks at the files, writes them, and checks coop then has nothing left to do.
/// It signs in to nothing, builds nothing and does not add the project to the window's list.
pub(super) async fn setup_for_real(window: WindowHandle<Shell>, dir: String, cx: &mut gpui::AsyncApp) -> bool {
    let wait = |_: &mut gpui::AsyncApp, what: &'static str, ready: fn(&onboard::Setup) -> bool| {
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
            open_first_setup_file(shell, cx)?;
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

/// Presses the open fork's Checks or Merge as its button does. None once an operation started;
/// otherwise the reason the window showed for starting nothing, such as a merge it holds, so a
/// live test says why at once instead of waiting for an exit that never comes.
pub(super) fn start_or_held(shell: &mut Shell, kind: model::OpKind, cx: &mut gpui::Context<Shell>) -> Option<String> {
    let before = shell.op.as_ref().map(|op| Arc::as_ptr(op) as usize);
    let told = shell.toast.as_ref().map(|t| t.at);
    shell.start_op(kind, cx);
    let after = shell.op.as_ref().map(|op| Arc::as_ptr(op) as usize);
    if after.is_some() && after != before {
        return None;
    }
    let warning = shell.toast.as_ref().filter(|t| t.failed && Some(t.at) != told).map(|t| t.text.to_string());
    Some(warning.unwrap_or_else(|| "the window started nothing and showed no reason".into()))
}

pub(super) async fn land_for_real(window: WindowHandle<Shell>, fork: String, kind: model::OpKind, cx: &mut gpui::AsyncApp) -> bool {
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
    let held = window.update(cx, |shell, _, cx| start_or_held(shell, kind, cx)).ok().flatten();
    if let Some(why) = held {
        println!("HELD  {why}");
        return false;
    }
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
    println!("--- what co:op printed");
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
