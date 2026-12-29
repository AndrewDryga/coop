//! Native interaction checks in a hidden window with simulated data.

use super::*;

/// The fewest draws a wait makes before it gives up. A quiet machine makes them in about 7 s, so
/// the ten-second limit ends a wait there. A process the machine starves of CPU draws, and runs the
/// app's own timers, seconds apart: there the draws end the wait, so it gets wall time in proportion.
const FEWEST_POLLS: u32 = 100;

/// Draws the window until `ready` holds, for at least ten seconds and `FEWEST_POLLS` draws, so a
/// check acts on what the window shows rather than on what a fixed wait hoped it would show.
/// False, naming `what`, when it never did.
async fn draw_until(
    window: gpui::AnyWindowHandle,
    cx: &mut gpui::AsyncApp,
    what: &str,
    mut ready: impl FnMut(&mut gpui::AsyncApp) -> bool,
) -> bool {
    let begun = std::time::Instant::now();
    let mut polls = 0;
    loop {
        polls += 1;
        let _ = cx.update_window(window, |_, window, cx| window.draw(cx).clear(cx));
        if ready(cx) {
            return true;
        }
        if begun.elapsed() > Duration::from_secs(10) && polls >= FEWEST_POLLS {
            println!("     not ready after {:.0} s and {polls} draws: {what}", begun.elapsed().as_secs_f32());
            return false;
        }
        cx.background_executor().timer(Duration::from_millis(50)).await;
    }
}

/// Where a frame draws the element `placed` under `key`, drawing the window until one does, as
/// long as `draw_until` waits: a control whose data arrives a frame or more later is waited for, not
/// missed. A place noted before the call does not count.
async fn drawn_box(window: gpui::AnyWindowHandle, cx: &mut gpui::AsyncApp, key: &str) -> Option<gpui::Bounds<gpui::Pixels>> {
    let _ = crate::controls::take_place(key);
    let mut at = None;
    draw_until(window, cx, &format!("{key} is drawn"), |_| {
        at = crate::controls::take_place(key);
        at.is_some()
    })
    .await;
    at
}

/// The middle of `drawn_box`.
async fn drawn_at(window: gpui::AnyWindowHandle, cx: &mut gpui::AsyncApp, key: &str) -> Option<gpui::Point<gpui::Pixels>> {
    drawn_box(window, cx, key).await.map(|b| b.center())
}

/// Points at something that moves while the window runs (a chart that scrolls with the clock, a
/// row the simulation moves): from blank space, then in each frame to where `find` says it is now,
/// until `shown` holds, as long as `draw_until` waits. Each move is drawn at once, so the place is
/// never more than one frame old. The last place pointed at, if any.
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
pub(super) async fn run(window: WindowHandle<Shell>, cx: &mut gpui::AsyncApp) -> bool {
    use gpui::{KeyDownEvent, Keystroke, Modifiers, MouseButton, MouseDownEvent, MouseMoveEvent, MouseUpEvent, PlatformInput};

    let any: gpui::AnyWindowHandle = window.into();
    cx.background_executor().timer(Duration::from_millis(1500)).await;
    // How many pointer events the test itself sent: a flow that claims to need only keys reads it
    // before and after.
    let mouse_sent = std::rc::Rc::new(std::cell::Cell::new(0usize));
    let send = |cx: &mut gpui::AsyncApp, events: Vec<PlatformInput>| {
        let pointer = events.iter().filter(|e| !matches!(e, PlatformInput::KeyDown(_) | PlatformInput::KeyUp(_) | PlatformInput::ModifiersChanged(_))).count();
        mouse_sent.set(mouse_sent.get() + pointer);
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
    // Presses the control `placed` under `key` where a frame draws it, once one has, and draws
    // what the press changed: whether it was drawn.
    let press_drawn = async |cx: &mut gpui::AsyncApp, key: &str| match drawn_at(any, cx, key).await {
        Some(at) => {
            click(cx, f32::from(at.x), f32::from(at.y));
            send(cx, vec![]);
            true
        }
        None => {
            println!("      {key} was not drawn");
            false
        }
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
    // Presses `stroke` until the keyboard reaches the control marked with the key context `name`,
    // for at most 200 presses: whether it did.
    let tab_to = |cx: &mut gpui::AsyncApp, stroke: &'static str, name: &str| {
        (0..200).any(|_| {
            key(cx, stroke);
            cx.update_window(any, |_, window, _| window.context_stack().last().is_some_and(|c| c.contains(name))).unwrap_or(false)
        })
    };
    // Presses `stroke` until the keyboard reaches the button that opens confirm card `opener`
    // (the Review header's main button, Sign and push all, Update from the remote), for at most
    // 200 presses: whether it did.
    let tab_onto = |cx: &mut gpui::AsyncApp, stroke: &'static str, opener: usize| {
        (0..200).any(|_| {
            key(cx, stroke);
            window.update(cx, |s, window, _| s.confirm_opener[opener].is_focused(window)).unwrap_or(false)
        })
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
    // The focus ring on the button drawn in `at`: a press that lets go away from it gives it the
    // focus without acting, and a key makes that a keyboard focus.
    // Returns the best contrast between a pixel the ring changed and the fill it covers, or 0
    // when fewer than 100 changed pixels stand apart from it by 3:1.
    let ring_contrast = |cx: &mut gpui::AsyncApp, at: Option<gpui::Bounds<gpui::Pixels>>| -> f32 {
        let Some(at) = at else { return 0. };
        let (x, y, w, h) = (f32::from(at.left()), f32::from(at.top()), f32::from(at.size.width), f32::from(at.size.height));
        let (away, modifiers) = (point(px(900.), px(20.)), Modifiers::default());
        let shot = |cx: &mut gpui::AsyncApp| {
            cx.update_window(any, |_, window, cx| {
                window.draw(cx).clear(cx);
                capture(window)
            })
            .ok()
            .and_then(Result::ok)
        };
        send(cx, vec![PlatformInput::MouseMove(MouseMoveEvent { position: away, pressed_button: None, modifiers })]);
        let Some(before) = shot(cx) else { return 0. };
        let at = point(px(x + w / 2.), px(y + h / 2.));
        let button = MouseButton::Left;
        send(
            cx,
            vec![
                PlatformInput::MouseMove(MouseMoveEvent { position: at, pressed_button: None, modifiers }),
                PlatformInput::MouseDown(MouseDownEvent { button, position: at, modifiers, click_count: 1, first_mouse: false }),
                PlatformInput::MouseMove(MouseMoveEvent { position: away, pressed_button: Some(button), modifiers }),
                PlatformInput::MouseUp(MouseUpEvent { button, position: away, modifiers, click_count: 1 }),
            ],
        );
        key(cx, "shift");
        let Some(after) = shot(cx) else { return 0. };
        let luminance = |p: &image::Rgba<u8>| {
            let lin = |c: u8| {
                let c = c as f32 / 255.;
                if c <= 0.03928 { c / 12.92 } else { ((c + 0.055) / 1.055).powf(2.4) }
            };
            0.2126 * lin(p[0]) + 0.7152 * lin(p[1]) + 0.0722 * lin(p[2])
        };
        let scale = after.width() as f32 / 1440.;
        let (mut best, mut ring) = (0f32, 0);
        for py in (y * scale) as u32..((y + h) * scale) as u32 {
            for px in (x * scale) as u32..((x + w) * scale) as u32 {
                let (old, new) = (before.get_pixel(px, py), after.get_pixel(px, py));
                if old == new {
                    continue;
                }
                let (a, b) = (luminance(old), luminance(new));
                let contrast = (a.max(b) + 0.05) / (a.min(b) + 0.05);
                // Edge pixels blend; the ring needs many that stand apart, not one.
                if contrast >= 3. {
                    ring += 1;
                }
                best = best.max(contrast);
            }
        }
        if ring < 100 { 0. } else { best }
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
    // Under Reduce Motion every mark drawn from the clock holds still: two frames half a second
    // apart on the Overview, with agents at work, draw the sidebar's marks alike, and the kind
    // marks in the Running list, which move while their work runs, and the Network chart, whose
    // time axis would slide with the clock. The simulation is held still for the two frames: a
    // step between them changes a running row's newest action, which is new data, not motion.
    let marks = |cx: &mut gpui::AsyncApp| {
        let image = cx.update_window(any, |_, window, cx| {
            window.draw(cx).clear(cx);
            capture(window)
        });
        let chart = window.update(cx, |shell, _, _| shell.chart_box.get()).ok()?;
        image.ok().and_then(Result::ok).map(|image| {
            // The column of the sidebar's state marks and agent icons, window points 10 to 60, and
            // the column of the Running list's kind marks, points 976 to 996, both the full height.
            let scale = image.width() / 1440;
            let side = image::imageops::crop_imm(&image, 10 * scale, 0, 50 * scale, image.height()).to_image();
            let running = image::imageops::crop_imm(&image, 976 * scale, 0, 20 * scale, image.height()).to_image();
            let at = |v: gpui::Pixels| (f32::from(v) * scale as f32) as u32;
            let plot = image::imageops::crop_imm(&image, at(chart.origin.x), at(chart.origin.y), at(chart.size.width), at(chart.size.height)).to_image();
            (side, running, plot)
        })
    };
    let simulate = |cx: &mut gpui::AsyncApp, on: bool| {
        let _ = window.update(cx, |shell, _, _| {
            shell.shared().active.store(on, std::sync::atomic::Ordering::Relaxed);
            shell.shared().update(|_| {});
        });
    };
    let _ = cx.update(|cx| cx.set_reduce_motion(true));
    simulate(cx, false);
    let first = marks(cx);
    cx.background_executor().timer(Duration::from_millis(500)).await;
    let second = marks(cx);
    simulate(cx, true);
    let _ = cx.update(|cx| cx.set_reduce_motion(false));
    let at_work = window.update(cx, |shell, _, _| shell.page == Page::Overview && !shell.shared().world.lock().unwrap().runs.is_empty()).unwrap_or(false);
    let charted = first.as_ref().is_some_and(|f| f.2.width() > 0 && f.2.height() > 0);
    check("under Reduce Motion two frames 500 ms apart draw the same marks", at_work && charted && first.is_some() && first == second);
    // Exercise an actual chat action through the drawer and the keyboard dispatcher.
    // Only the demo runs exist here. A press cannot stop a real box.
    {
        let project = "atlas-api";
        let fixture = window
            .update(cx, |s, _, cx| {
                let (dir, id) = {
                    let world = s.shared().world.lock().ok()?;
                    (world.project(project)?.path.clone(), world.runs.iter().find(|r| r.project == project)?.id.clone())
                };
                let thread = acp::Thread::shown_in(&dir, vec![acp::Item::You("Which box?".into())], acp::State::Waiting);
                let old = s.project_threads.insert(project.into(), thread.clone());
                s.show_agent(project, cx);
                Some((id, thread, old))
            })
            .ok()
            .flatten();
        check("the simulated agent has a running box", fixture.is_some());
        if let Some((id, thread, old)) = fixture {
            send(cx, vec![]);
            let before = crate::controls::guarded_all();
            thread.push(acp::Item::Agent(format!("```actions\nstop-box {id}\n```")));
            let _ = window.update(cx, |s, window, cx| {
                window.focus(&s.panel_handle(crate::panels::Panel::Drawer).clone(), cx);
                cx.notify();
            });
            send(cx, vec![]);
            let stop = crate::controls::guarded_all().into_iter().find(|h| !before.contains(h));
            let state = |cx: &mut gpui::AsyncApp| {
                window
                    .update(cx, |s, _, _| (s.delete_armed.is_some(), s.offers_taken.keys().filter(|k| k.0 == thread.key()).count()))
                    .unwrap_or((true, usize::MAX))
            };
            let reached = stop.as_ref().is_some_and(|stop| {
                (0..32).any(|_| {
                    let _ = window.update(cx, |s, _, _| s.rest());
                    key(cx, "tab");
                    window.update(cx, |_, window, _| stop.is_focused(window)).unwrap_or(false)
                })
            });
            check("Tab reaches Stop in an agent reply", reached);
            if reached {
                let repeat = |cx: &mut gpui::AsyncApp, stroke: &'static str| {
                    let _ = window.update(cx, |s, _, _| s.rest());
                    let key = Keystroke::parse(stroke).unwrap();
                    send(
                        cx,
                        vec![
                            PlatformInput::KeyDown(KeyDownEvent { keystroke: key.clone(), is_held: false, prefer_character_input: false }),
                            PlatformInput::KeyDown(KeyDownEvent { keystroke: key.clone(), is_held: true, prefer_character_input: false }),
                            PlatformInput::KeyUp(gpui::KeyUpEvent { keystroke: key }),
                        ],
                    );
                };
                key(cx, "enter");
                let immediate = state(cx);
                repeat(cx, "enter");
                check("immediate and held Return leave the chat Stop button unarmed", immediate == (false, 0) && state(cx) == (false, 0));
                key(cx, "tab");
                key(cx, "shift-tab");
                check(
                    "Shift-Tab returns to the same Stop button",
                    window.update(cx, |_, window, _| stop.as_ref().is_some_and(|h| h.is_focused(window))).unwrap_or(false),
                );
                key(cx, "space");
                let immediate = state(cx);
                repeat(cx, "space");
                check("immediate and held Space leave the chat Stop button unarmed", immediate == (false, 0) && state(cx) == (false, 0));
                let _ = window.update(cx, |s, _, _| s.rest());
                key(cx, "space");
                let armed = state(cx);
                let _ = window.update(cx, |s, _, cx| {
                    s.rest();
                    cx.notify();
                });
                send(cx, vec![]);
                let tip = window.update(cx, |s, window, _| s.focus_tip(window).map(|(text, _)| text.to_string())).ok().flatten();
                check(
                    "the focused Stop confirmation names the selected project and box",
                    tip.is_some_and(|text| text.ends_with(&format!("in {project} (box {id})."))),
                );
                snap(cx, "chat-stop");
                key(cx, "escape");
                let cancelled = state(cx);
                key(cx, "enter");
                check(
                    "Escape cancels chat Stop even when Return follows",
                    armed == (true, 0) && cancelled == (false, 0) && state(cx) == (false, 0),
                );
                let _ = window.update(cx, |s, _, _| s.rest());
                key(cx, "enter");
                let armed = state(cx);
                let _ = window.update(cx, |s, _, _| s.rest());
                key(cx, "space");
                check(
                    "two deliberate presses of chat Stop arm and then stop the named box once",
                    armed == (true, 0)
                        && state(cx) == (false, 1)
                        && window
                            .update(cx, |s, _, _| s.toast.as_ref().is_some_and(|t| t.text == format!("Simulated: stopped box {id}")))
                            .unwrap_or(false),
                );
            }
            let _ = window.update(cx, |s, window, cx| {
                s.switch_agent(None, cx);
                s.project_threads.remove(project);
                if let Some(old) = old {
                    s.project_threads.insert(project.into(), old);
                }
                s.offers_taken.retain(|k, _| k.0 != thread.key());
                s.delete_armed = None;
                s.toast = None;
                window.blur(cx);
            });
            send(cx, vec![]);
        }
    }
    // A restart gives the same conversation a new window key.
    {
        let project = "atlas-api";
        let folder = std::env::temp_dir().join(format!("coop-gui-offers-{}", std::process::id()));
        std::fs::create_dir(&folder).unwrap();
        let dir = window.update(cx, |s, _, _| s.shared().world.lock().unwrap().project(project).unwrap().path.clone()).unwrap();
        let spec = || acp::Spec { dir: dir.clone(), file: folder.join("chat.json").to_string_lossy().into_owned(), ..Default::default() };
        let titles = ["Add a retry to the export", "Document the new option", "Review the output"];
        let text = format!("Here are the next steps.\n\n```actions\ntask {}\n```", titles.join("\ntask "));
        let saved = serde_json::json!({"items":[{"kind":"agent","text":text}]});
        std::fs::write(&spec().file, saved.to_string()).unwrap();
        let thread = acp::Thread::open(spec());
        let (old, filed) = window
            .update(cx, |s, _, cx| {
                let old = s.project_threads.insert(project.into(), thread.clone());
                s.show_agent(project, cx);
                // The first was filed by an older version with no receipts.
                {
                    let mut facts = s.offer_facts.borrow_mut();
                    let row = &mut facts.projects.get_mut(project).unwrap().tasks[0];
                    row.title = titles[0].into();
                    row.more.queue = ".agent/tasks".into();
                }
                s.toast = None;
                s.take_offer((thread.key(), 0, 1000), &dir, "task", titles[0], cx);
                let legacy = s.toast.is_none();
                s.note_offers(&s.shared().world.lock().unwrap());
                s.take_offer((thread.key(), 0, 1001), &dir, "task", titles[1], cx);
                let filed = s.toast.is_some();
                s.offers_taken.retain(|k, _| k.0 != thread.key());
                (old, legacy && filed)
            })
            .unwrap();
        acp::finish_saves(Duration::from_secs(5));
        let again = acp::Thread::open(spec());
        let _ = window.update(cx, |s, _, cx| {
            s.project_threads.insert(project.into(), again.clone());
            s.toast = None;
            cx.notify();
        });
        send(cx, vec![]);
        snap(cx, "chat-filed");
        let once = window
            .update(cx, |s, window, cx| {
                let retry = (again.key(), 0, 1002);
                s.offers_taken.insert(retry, ("task".into(), titles[2].into()));
                s.finish_offer(retry, false);
                let mut once = !s.offers_taken.contains_key(&retry);
                for (i, title) in titles.iter().enumerate() {
                    s.toast = None;
                    s.take_offer((again.key(), 0, 1000 + i), &dir, "task", title, cx);
                    once &= s.toast.is_some() == (i == 2);
                }
                s.switch_agent(None, cx);
                s.project_threads.remove(project);
                if let Some(old) = old {
                    s.project_threads.insert(project.into(), old);
                }
                s.offers_taken.retain(|k, _| k.0 != again.key());
                s.toast = None;
                window.blur(cx);
                once
            })
            .unwrap_or(false);
        check("a reopened chat cannot file the same tasks twice and a third offer still works", filed && once);
        acp::finish_saves(Duration::from_secs(5));
        let _ = std::fs::remove_dir_all(folder);
        send(cx, vec![]);
    }
    key(cx, "cmd-,");
    check("Command-comma opens Settings", window.update(cx, |s, _, _| s.sheet == Some(ui::Sheet::Settings)).unwrap_or(false));
    // Simulate a scheduled offer in the hidden window. No actual updater runs here.
    let _ = window.update(cx, |s, _, cx| {
        let last_check = Some(std::time::SystemTime::now());
        s.update_status = Some(updater::Status { checks: true, downloads: false, ready: false, offered: true, last_check });
        cx.notify();
    });
    snap(cx, "mac-settings");
    let before = window.update(cx, |s, _, _| s.preferences).unwrap_or_default();
    // Settings' controls, pressed where they are drawn.
    let press_placed = |cx: &mut gpui::AsyncApp, key: &str| {
        let _ = crate::controls::take_place(key);
        let _ = cx.update_window(window.into(), |_, window, cx| window.draw(cx).clear(cx));
        match crate::controls::take_place(key).map(|b| b.center()) {
            Some(at) => click(cx, f32::from(at.x), f32::from(at.y)),
            None => println!("      {key} was not drawn"),
        }
    };
    press_placed(cx, "settings idle 10");
    check("the timeout segment changes the Super Agent limit", window.update(cx, |s, _, _| s.preferences.idle_minutes == 10).unwrap_or(false));
    let _ = window.update(cx, |s, _, _| s.preferences = before);
    key(cx, "escape");
    check("Escape dismisses Settings", window.update(cx, |s, _, _| s.sheet.is_none()).unwrap_or(false));
    // A Markdown file opens over the window, a diagram in it is drawn, and Escape closes it.
    let page = std::env::temp_dir().join(format!("coop-gui-selftest-page-{}.md", std::process::id()));
    let _ = std::fs::write(&page, "# Page\n\n```mermaid\ngraph LR\nA[Start] --> B{Ok?}\nB -->|yes| C\n```\n\n```actions\nstop now\n```\n");
    let _ = window.update(cx, |s, _, cx| s.read_document(&page.to_string_lossy(), cx));
    snap(cx, "document");
    check("a Markdown file opens in the reader", window.update(cx, |s, _, _| s.sheet == Some(ui::Sheet::Document)).unwrap_or(false));
    key(cx, "escape");
    check("Escape closes the reader", window.update(cx, |s, _, _| s.sheet.is_none()).unwrap_or(false));
    let _ = std::fs::remove_file(&page);
    // The Presets page: a row opens its texts, a change stays unsaved, and Escape closes one layer.
    let _ = window.update(cx, |s, window, cx| {
        s.toggle_picker(1, "agent", "/demo", cx);
        s.manage_presets(true, window, cx);
    });
    check("Add preset opens a name field and closes the picker", window.update(cx, |s, _, _| {
        s.page == Page::Loadout && s.run_menu.is_none() && s.leave_preset_name()
    }).unwrap_or(false));
    let _ = window.update(cx, |s, window, cx| s.manage_presets(false, window, cx));
    press_placed(cx, "preset row frontier");
    check("a preset's row opens its page", window.update(cx, |s, _, _| s.on_preset()).unwrap_or(false));
    press_placed(cx, "preset role thinker");
    check("a preset's row opens its texts", window.update(cx, |s, _, cx| s.presets.editing(cx) == (false, Some(1))).unwrap_or(false));
    let field = window.update(cx, |s, _, _| s.presets.reason_field()).ok().flatten();
    let _ = cx.update(|cx| field.map(|field| field.update(cx, |i, cx| i.set_text("Flaky tests", cx))));
    check("a typed reason is a change to save", window.update(cx, |s, _, cx| s.presets.editing(cx).0).unwrap_or(false));
    snap(cx, "mac-presets");
    let _ = window.update(cx, |s, window, cx| s.stage_presets("model", window, cx));
    key(cx, "escape");
    check("Escape closes the menu and keeps the preset", window.update(cx, |s, _, _| s.run_menu.is_none() && s.on_preset()).unwrap_or(false));
    use crate::views::loadout::Kind;
    key(cx, "escape");
    let table = window.update(cx, |s, _, _| !s.on_preset() && s.loadout.tab == Some(Kind::Presets)).unwrap_or(false);
    let _ = window.update(cx, |s, window, cx| s.stage_presets("new", window, cx));
    // The first press leaves the field, the next the name.
    key(cx, "escape");
    key(cx, "escape");
    let named = window.update(cx, |s, _, _| s.loadout.tab == Some(Kind::Presets)).unwrap_or(false);
    key(cx, "escape");
    let left = window.update(cx, |s, _, _| s.loadout.tab.is_none()).unwrap_or(false);
    check("Escape leaves a preset, then a new one's name, then the table", table && named && left);
    let frontier = || (String::new(), "frontier".to_string());
    let back = window.update(cx, |s, _, cx| {
        s.loadout_step("presets", cx);
        s.pick_preset(frontier(), cx);
        s.presets.editing(cx).0
    });
    check("leaving a preset keeps the change", back.unwrap_or(false));
    let kept = window.update(cx, |s, _, cx| {
        let text = s.drafts_text(cx);
        s.presets = Default::default();
        s.read_drafts(&text);
        let waits = s.drafts_text(cx) == text;
        s.read_presets(cx);
        s.pick_preset(frontier(), cx);
        waits && s.presets.editing(cx).0
    });
    check("a restart keeps a preset's unsaved change", kept.unwrap_or(false));
    let _ = window.update(cx, |s, window, cx| s.stage_presets("effort", window, cx));
    let pinned = press_drawn(cx, "preset account work").await;
    let _ = window.update(cx, |s, window, cx| s.stage_presets("helper", window, cx));
    let native = press_drawn(cx, "preset provider codex").await;
    check("Codex has its own account picker and keeps the helper effort", pinned && native && window.update(cx, |s, _, _| {
        s.presets.edited_target(1).is_some_and(|r| r.agent == "codex" && r.accounts == ["work"] && r.effort == "xhigh")
    }).unwrap_or(false));
    let _ = window.update(cx, |s, window, cx| s.stage_presets("helper", window, cx));
    let custom = press_drawn(cx, "preset provider openrouter").await;
    check("OpenRouter is a helper provider with its own models", custom && window.update(cx, |s, _, _| {
        s.presets.edited_target(1).is_some_and(|r| r.accounts == ["openrouter"] && !r.model.is_empty())
    }).unwrap_or(false));
    let gone = window.update(cx, |s, _, cx| s.presets.lose_picked(cx));
    check("an edited preset whose files are gone stays in view", gone.unwrap_or(false));
    let _ = window.update(cx, |s, _, cx| {
        s.presets = Default::default();
        s.loadout.tab = None;
        s.go(Page::Overview, cx);
    });
    // A sheet opened over a staged offer reads no updater on simulated data, so the offer stays.
    key(cx, "cmd-,");
    key(cx, "escape");
    check("the sidebar offers the update after a sheet opened and closed", drawn_at(any, cx, "rail update").await.is_some());
    snap(cx, "mac-update");
    let _ = window.update(cx, |s, window, cx| {
        s.update_status = None;
        s.check_updates(window, cx);
    });
    check("a build without Sparkle shows About", window.update(cx, |s, _, _| s.sheet == Some(ui::Sheet::About)).unwrap_or(false));
    snap(cx, "mac-about");
    key(cx, "escape");
    // A runtime problem Settings cannot name more closely offers Diagnostics as its next step.
    let _ = window.update(cx, |s, window, cx| s.stage_settings("configuration", window, cx));
    snap(cx, "settings-runtime-problem");
    press_placed(cx, "settings diagnostics");
    let shown = window.update(cx, |s, _, _| s.sheet.is_none() && s.diagnostics.open).unwrap_or(false);
    check("Show Diagnostics in Settings closes the sheet and opens Diagnostics", shown);
    let _ = window.update(cx, |s, _, cx| {
        s.runtime_warning = None;
        s.diagnostics.open = false;
        s.go(Page::Overview, cx);
    });
    // Clearing the last request keeps the two Overview columns aligned.
    check("Overview shows the Needs you panel while something waits", drawn_at(any, cx, "overview needs").await.is_some());
    // An agent's unread answer is listed again each frame, so the check looks at a project with no
    // conversation, where nothing comes back.
    let (waiting, chosen) = window
        .update(cx, |s, _, cx| {
            let waiting = s.shared().world.lock().map(|w| w.needs.clone()).unwrap_or_default();
            let quiet = s.shared().world.lock().ok().and_then(|w| {
                w.projects.iter().map(|p| p.name.clone()).find(|name| !s.threads.keys().chain(s.fork_threads.keys()).any(|(p, _)| p == name))
            });
            let chosen = s.scope.project.clone();
            s.set_scope(quiet, None, cx);
            s.shared().update(|w| w.needs.clear());
            (waiting, chosen)
        })
        .unwrap_or_default();
    let _ = crate::controls::take_place("overview needs");
    let _ = crate::controls::take_place("overview running");
    for _ in 0..3 {
        let _ = cx.update_window(any, |_, window, cx| window.draw(cx).clear(cx));
    }
    let pair = crate::controls::take_place("overview needs").zip(crate::controls::take_place("overview running"));
    check("Overview keeps Needs you and Running equally wide when nothing waits", pair.is_some_and(|(needs, running)| {
        needs.size.width > px(0.) && (f32::from(needs.size.width) - f32::from(running.size.width)).abs() <= 1.
    }));
    // An empty list shows its title and no sentence under it: Needs you with nothing waiting, and
    // Blocked activity under a search that finds nothing.
    let _ = window.update(cx, |s, _, cx| s.go(Page::Needs, cx));
    let needs_title = drawn_box(any, cx, "empty Nothing waits for you").await.is_some();
    let needs_hint = crate::controls::take_place("empty hint Nothing waits for you").is_some();
    // The empty list with the keyboard on it: a thin frame a little inside its page.
    let _ = window.update(cx, |shell, window, cx| {
        let list = shell.list_handle(crate::panels::List::Main).clone();
        window.focus(&list, cx);
        cx.notify();
    });
    key(cx, "down");
    send(cx, vec![]);
    snap(cx, "empty-list-keyed");
    let _ = window.update(cx, |s, _, cx| {
        s.open_activity(false, false, cx);
        s.activity.search.update(cx, |i, cx| i.set_text("zzzzqq", cx));
    });
    let activity_title = drawn_box(any, cx, "empty No matches").await.is_some();
    let activity_hint = crate::controls::take_place("empty hint No matches").is_some();
    let _ = window.update(cx, |s, _, cx| {
        s.activity.search.update(cx, |i, cx| i.set_text("", cx));
        s.activity.open = false;
        s.go(Page::Overview, cx);
    });
    check(
        "the empty Needs you page and Blocked activity show a title and no sentence under it",
        needs_title && !needs_hint && activity_title && !activity_hint,
    );
    let _ = window.update(cx, |s, _, cx| {
        s.shared().update(|w| w.needs = waiting);
        s.set_scope(chosen, None, cx);
    });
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
            gpui::point(gpui::px(70.), gpui::px(660.)),
            gpui::point(gpui::px(74.), gpui::px(594.)),
            gpui::point(gpui::px(70.), gpui::px(460.)),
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
                    worktree: Some(model::Worktree::default()),
                    ..Default::default()
                });
            });
            shell.set_scope(Some("child".into()), None, cx);
            shell.open_branch("child", cx);
            shell.remove_worktree("child", false, cx);
            let protected = shell.scope.project.as_deref() == Some("child");
            shell.confirm_discard = true;
            shell.remove_worktree("child", false, cx);
            let ok = protected && shell.scope.project.as_deref() == Some("parent") && !shell.scope.has_project("child");
            shell.shared().update(|w| w.projects.retain(|p| p.name != "parent"));
            ok
        });
        check("removing the selected worktree returns to its parent", restored.unwrap_or(false) && names(cx) == before);
        let _ = window.update(cx, |shell, _, cx| shell.set_scope(None, None, cx));
    }
    key(cx, "ctrl-1");
    press_drawn(cx, "tile-shipped").await;
    check("the Tasks done today tile opens the Tasks page", state(cx).0 == Page::Tasks);
    key(cx, "ctrl-1");
    press_drawn(cx, "limit line 0").await;
    snap(cx, "limit-row");
    check("an account's limit on the Overview opens the Accounts page", state(cx).0 == Page::Accounts);
    key(cx, "ctrl-1");
    check("Option-Command-1 returns to the Overview", state(cx).0 == Page::Overview);
    // A long list keeps the rows it drew across a change of page, as it keeps its scroll place.
    let _ = window.update(cx, |shell, _, _| shell.rows_shown("column-selftest", 37, 100));
    key(cx, "ctrl-3");
    key(cx, "ctrl-1");
    let rows = window.update(cx, |shell, _, _| shell.rows_shown("column-selftest", 10, 100)).unwrap_or(0);
    check("a list keeps its drawn rows across a change of page", rows == 37);
    key(cx, "ctrl-3");
    key(cx, "ctrl-4");
    key(cx, "cmd-[");
    check("cmd-[ goes back to the page before", state(cx).0 == Page::Tasks);
    key(cx, "cmd-]");
    check("cmd-] goes forward again", state(cx).0 == Page::Review);
    // The keys for daily actions. Cmd-F puts the cursor in the page's search field.
    key(cx, "cmd-f");
    let found = window.update(cx, |s, window, cx| gpui::Focusable::focus_handle(s.review_search.read(cx), cx).is_focused(window)).unwrap_or(false);
    check("cmd-f puts the cursor in the Review page's search", found);
    // Cmd-N is a shortcut with Cmd, so it works from a text field too.
    key(cx, "cmd-n");
    check("cmd-n opens the New task form", window.update(cx, |s, _, _| s.page == Page::Tasks && s.creating).unwrap_or(false));
    let _ = window.update(cx, |s, window, cx| {
        s.cancel_task(cx);
        window.blur(cx);
    });
    key(cx, "cmd-shift-n");
    let first = window.update(cx, |s, _, _| s.need_cursor.clone()).ok().flatten();
    key(cx, "cmd-shift-n");
    let second = window.update(cx, |s, _, _| s.need_cursor.clone()).ok().flatten();
    check("cmd-shift-n opens one need, then the next", first.is_some() && second.is_some() && first != second);
    let _ = window.update(cx, |s, _, cx| {
        s.close_approval(cx);
        s.close_task(cx);
        s.scope = Default::default();
        s.go(Page::Review, cx);
    });
    key(cx, "cmd-/");
    check("cmd-/ opens the shortcut guide", window.update(cx, |s, _, _| s.sheet == Some(ui::Sheet::Shortcuts)).unwrap_or(false));
    snap(cx, "shortcut-guide");
    // Cmd-W closes what is open before it closes the window, which would end this test.
    key(cx, "cmd-w");
    check("cmd-w closes the open sheet, not the window", window.update(cx, |s, _, _| s.sheet.is_none()).unwrap_or(false));
    send(cx, vec![]);
    snap(cx, "review-list");
    // A list is one Tab stop, so a round of Tab on Review stays short however many rows it has.
    let _ = window.update(cx, |_, window, cx| window.blur(cx));
    send(cx, vec![]);
    let mut seen: Vec<gpui::FocusHandle> = Vec::new();
    for _ in 0..200 {
        key(cx, "tab");
        match window.update(cx, |_, window, cx| window.focused(cx)).ok().flatten() {
            Some(at) if !seen.contains(&at) => seen.push(at),
            _ => break,
        }
    }
    let stops = seen.len();
    println!("      Review: {stops} Tab stops in one round");
    // 21 on the demo data now: the open fork's tab strip is one stop. Four of them are the open
    // row's own buttons, which leave the Tab order with the row buttons, and the upper bound goes
    // to 20 then. The lower bound fails a round counted on a page that shows no sidebar or
    // detail, which would prove nothing.
    check("one round of Tab on Review is between 10 and 22 stops", (10..22).contains(&stops));
    // A row's own buttons: Tab from the list goes to the buttons of the row the arrows are on,
    // and Shift-Tab comes back to the list.
    let _ = window.update(cx, |s, window, cx| window.focus(&s.list_handle(crate::panels::List::Main).clone(), cx));
    send(cx, vec![]);
    key(cx, "down");
    key(cx, "tab");
    let inside = window
        .update(cx, |s, window, cx| {
            let list = s.list_handle(crate::panels::List::Main);
            list.contains_focused(window, cx) && !list.is_focused(window)
        })
        .unwrap_or(false);
    key(cx, "shift-tab");
    let back = window.update(cx, |s, window, _| s.list_handle(crate::panels::List::Main).is_focused(window)).unwrap_or(false);
    check("Tab from a list goes to the chosen row's own buttons, and Shift-Tab comes back", inside && back);
    let _ = window.update(cx, |_, window, cx| window.blur(cx));
    send(cx, vec![]);
    // The board: the arrows move a ring of their own and open nothing, Return opens the card and
    // takes the keyboard into its panel, and a fresh Up on the top card reaches the column's button.
    let _ = window.update(cx, |s, window, cx| {
        s.go(Page::Tasks, cx);
        window.blur(cx);
    });
    send(cx, vec![]);
    key(cx, "down");
    key(cx, "down");
    key(cx, "right");
    let moved = window.update(cx, |s, _, _| (s.board_cursor.clone(), s.task.clone())).unwrap_or((None, None));
    check("on the board the arrows move a cursor and open no task", matches!(moved, (Some(ui::ListStep::Task(..)), None)));
    snap(cx, "board-cursor");
    key(cx, "enter");
    let opened = window
        .update(cx, |s, window, cx| {
            let same = matches!((&moved.0, &s.task), (Some(ui::ListStep::Task(p, t)), Some((op, ot))) if p == op && t == ot);
            same && s.board_cursor.is_none() && s.panel_now(window, cx) == crate::panels::Panel::Detail
        })
        .unwrap_or(false);
    check("Return opens the card the arrows are on and the keyboard is in its panel", opened);
    // Escape comes back out: from the task's panel to the card it was opened from.
    key(cx, "escape");
    send(cx, vec![]);
    send(cx, vec![]);
    let back = window
        .update(cx, |s, window, cx| s.task.is_none() && s.board_cursor == moved.0 && s.list_now(window, cx) == Some(crate::panels::List::Main))
        .unwrap_or(false);
    check("Escape in a task's panel closes it and the keyboard is back on its card", back);
    // Space picks the card the arrows are on, as a Command-click does: the first is the open
    // task, a second card makes a selection of two, and the ring stays on the card.
    key(cx, "space");
    send(cx, vec![]);
    let first = window
        .update(cx, |s, window, _| {
            let on = matches!((&moved.0, &s.task), (Some(ui::ListStep::Task(p, t)), Some((op, ot))) if p == op && t == ot);
            on && s.board_cursor == moved.0 && s.list_handle(crate::panels::List::Main).is_focused(window) && s.picked.is_empty()
        })
        .unwrap_or(false);
    key(cx, "down");
    if window.update(cx, |s, _, _| s.board_cursor == moved.0).unwrap_or(true) {
        key(cx, "up");
    }
    key(cx, "space");
    send(cx, vec![]);
    let two = window.update(cx, |s, _, _| s.picked.len() == 2 && s.task.is_none() && s.board_cursor != moved.0 && s.board_cursor.is_some()).unwrap_or(false);
    // A space typed in a search field is a space: the list's key does not take it.
    let _ = window.update(cx, |s, window, cx| {
        let field = gpui::Focusable::focus_handle(s.task_search.read(cx), cx);
        window.focus(&field, cx);
    });
    send(cx, vec![]);
    for c in ["a", " ", "b"] {
        let _ = cx.update_window(any, |_, window, cx| {
            let key = if c == " " { "space" } else { c };
            window.dispatch_keystroke(gpui::Keystroke { modifiers: gpui::Modifiers::default(), key: key.to_string(), key_char: Some(c.to_string()) }, cx);
        });
    }
    send(cx, vec![]);
    let typed = window.update(cx, |s, _, cx| s.task_search.read(cx).text() == "a b" && s.picked.len() == 2).unwrap_or(false);
    let _ = window.update(cx, |s, window, cx| {
        s.task_search.update(cx, |input, cx| input.set_text("", cx));
        s.picked.clear();
        window.focus(&s.list_handle(crate::panels::List::Main).clone(), cx);
        cx.notify();
    });
    send(cx, vec![]);
    check("Space picks the card the arrows are on, a second card makes two, and a space in a field is typed", first && two && typed);
    // Option with Down moves the project the arrows are on one place down, and Option-Up back.
    let names = |cx: &mut gpui::AsyncApp| {
        window
            .update(cx, |s, _, _| {
                let world = s.shared().world.lock().unwrap();
                world.projects.iter().filter(|p| p.worktree_of.is_empty()).map(|p| p.name.clone()).collect::<Vec<_>>()
            })
            .unwrap_or_default()
    };
    let order = names(cx);
    let _ = window.update(cx, |s, window, cx| {
        s.rail_cursor = order.first().map(|name| ui::ListStep::Scope(Some(name.clone()), None));
        window.focus(&s.list_handle(crate::panels::List::Projects).clone(), cx);
        cx.notify();
    });
    send(cx, vec![]);
    key(cx, "alt-down");
    send(cx, vec![]);
    let down = names(cx);
    key(cx, "alt-up");
    send(cx, vec![]);
    let up = names(cx);
    let _ = window.update(cx, |s, window, cx| {
        s.rail_cursor = None;
        window.focus(&s.list_handle(crate::panels::List::Main).clone(), cx);
        cx.notify();
    });
    send(cx, vec![]);
    check(
        "Option with an arrow moves the sidebar's project one place and back",
        order.len() > 1 && down.first() == order.get(1) && down.get(1) == order.first() && up == order,
    );
    // Escape in a field keeps the text and gives the keyboard to the list; the next Escape, in
    // the list, clears the search; Down in the search field goes to the list too.
    let _ = window.update(cx, |s, window, cx| {
        s.task_search.update(cx, |input, cx| input.set_text("a", cx));
        let field = gpui::Focusable::focus_handle(s.task_search.read(cx), cx);
        window.focus(&field, cx);
    });
    send(cx, vec![]);
    key(cx, "escape");
    send(cx, vec![]);
    let kept = window.update(cx, |s, window, cx| s.task_search.read(cx).text() == "a" && s.list_now(window, cx) == Some(crate::panels::List::Main)).unwrap_or(false);
    check("Escape in a search field keeps its text and the keyboard goes to the list", kept);
    key(cx, "escape");
    send(cx, vec![]);
    let cleared = window.update(cx, |s, window, cx| s.task_search.read(cx).text().is_empty() && s.list_now(window, cx) == Some(crate::panels::List::Main)).unwrap_or(false);
    check("a second Escape, in the list, clears the search that filters it", cleared);
    let _ = window.update(cx, |s, window, cx| {
        let field = gpui::Focusable::focus_handle(s.task_search.read(cx), cx);
        window.focus(&field, cx);
    });
    send(cx, vec![]);
    key(cx, "down");
    send(cx, vec![]);
    check("Down in a search field goes to the list", window.update(cx, |s, window, cx| s.list_now(window, cx) == Some(crate::panels::List::Main)).unwrap_or(false));
    // A letter typed over the list starts the search with that letter in it; Return goes back to
    // the list; a letter with Command held, or typed into a field, starts nothing.
    let type_key = |cx: &mut gpui::AsyncApp, c: &str, platform: bool| {
        let keystroke = Keystroke { modifiers: Modifiers { platform, ..Modifiers::default() }, key: c.to_string(), key_char: (!platform).then(|| c.to_string()) };
        send(cx, vec![PlatformInput::KeyDown(KeyDownEvent { keystroke: keystroke.clone(), is_held: false, prefer_character_input: false })]);
        send(cx, vec![PlatformInput::KeyUp(gpui::KeyUpEvent { keystroke })]);
    };
    let search = |cx: &mut gpui::AsyncApp| window.update(cx, |s, window, cx| (s.task_search.read(cx).text(), gpui::Focusable::focus_handle(s.task_search.read(cx), cx).is_focused(window))).unwrap_or_default();
    type_key(cx, "y", true);
    let untouched = search(cx) == (String::new(), false);
    type_key(cx, "s", false);
    let started = search(cx) == ("s".to_string(), true);
    key(cx, "enter");
    send(cx, vec![]);
    let listed = window.update(cx, |s, window, cx| s.list_now(window, cx) == Some(crate::panels::List::Main)).unwrap_or(false);
    type_key(cx, "o", false);
    let added = search(cx) == ("so".to_string(), true);
    check("a letter typed over the list starts its search, Return goes back to the list, and the next letter is added", untouched && started && listed && added);
    let _ = window.update(cx, |s, window, cx| {
        s.task_search.update(cx, |input, cx| input.set_text("", cx));
        window.focus(&s.list_handle(crate::panels::List::Main).clone(), cx);
    });
    send(cx, vec![]);
    // A page key puts the keyboard in that page's list; there Return goes into the row's panel,
    // on its tabs, and Escape comes back to the list with the panel still open.
    let _ = window.update(cx, |_, window, cx| window.blur(cx));
    send(cx, vec![]);
    key(cx, "ctrl-4");
    send(cx, vec![]);
    send(cx, vec![]);
    check(
        "a page key puts the keyboard in the page's list",
        window.update(cx, |s, window, cx| s.page == Page::Review && s.list_now(window, cx) == Some(crate::panels::List::Main)).unwrap_or(false),
    );
    key(cx, "enter");
    send(cx, vec![]);
    let inside = window
        .update(cx, |s, window, cx| {
            let on_tabs = window.focused(cx).and_then(|at| crate::controls::strip_of(&at)).is_some_and(|(strip, i)| strip[i].kind == crate::controls::Strip::Tabs);
            s.panel_now(window, cx) == crate::panels::Panel::Detail && on_tabs
        })
        .unwrap_or(false);
    check("Return on a Review row puts the keyboard on the tabs of its panel", inside);
    key(cx, "escape");
    send(cx, vec![]);
    check(
        "Escape in a panel beside the list gives the keyboard back to the list",
        window.update(cx, |s, window, cx| s.list_now(window, cx) == Some(crate::panels::List::Main)).unwrap_or(false),
    );
    let _ = window.update(cx, |s, window, cx| {
        s.go(Page::Tasks, cx);
        s.board_cursor = None;
        window.blur(cx);
    });
    send(cx, vec![]);
    key(cx, "down");
    key(cx, "down");
    key(cx, "right");
    key(cx, "enter");
    let _ = window.update(cx, |s, window, cx| {
        s.close_task(cx);
        window.blur(cx);
    });
    send(cx, vec![]);
    key(cx, "down");
    key(cx, "down");
    // A held Up stops at the top card: a second key-down with no key-up between is a repeat.
    if let Ok(up) = Keystroke::parse("up") {
        let down = |held| PlatformInput::KeyDown(KeyDownEvent { keystroke: up.clone(), is_held: held, prefer_character_input: false });
        send(cx, vec![down(false)]);
        send(cx, vec![down(true)]);
        let stayed = window.update(cx, |s, window, _| !s.column_focus.is_focused(window) && s.board_cursor.is_some()).unwrap_or(false);
        send(cx, vec![PlatformInput::KeyUp(gpui::KeyUpEvent { keystroke: up.clone() })]);
        check("a held Up stops at the top card of the column", stayed);
    }
    key(cx, "up");
    check("a fresh Up on the top card reaches the column's own button", window.update(cx, |s, window, _| s.column_focus.is_focused(window)).unwrap_or(false));
    key(cx, "down");
    check("Down from the column's button returns to the cards", window.update(cx, |s, window, cx| s.list_now(window, cx) == Some(crate::panels::List::Main)).unwrap_or(false));
    // The board is one Tab stop, so a round of Tab on Tasks stays short however many cards it has.
    let _ = window.update(cx, |_, window, cx| window.blur(cx));
    send(cx, vec![]);
    let mut seen: Vec<gpui::FocusHandle> = Vec::new();
    for _ in 0..200 {
        key(cx, "tab");
        match window.update(cx, |_, window, cx| window.focused(cx)).ok().flatten() {
            Some(at) if !seen.contains(&at) => seen.push(at),
            _ => break,
        }
    }
    println!("      Tasks: {} Tab stops in one round", seen.len());
    // 16 on the demo data: the board, the grouping segments and the label chips are one stop each.
    check("one round of Tab on Tasks is between 5 and 20 stops", (5..20).contains(&seen.len()));
    // A strip is one stop: Tab lands on its chosen member, the arrows move the ring and choose
    // nothing, Return chooses, and Tab leaves the strip from any member.
    let in_strip = |cx: &mut gpui::AsyncApp| {
        window
            .update(cx, |_, window, cx| window.focused(cx).and_then(|at| crate::controls::strip_of(&at)).map(|(strip, i)| (strip[i].strip, i, strip.len(), crate::controls::strip_entry(&strip))))
            .ok()
            .flatten()
    };
    let segments = seen.iter().find(|h| crate::controls::strip_of(h).is_some_and(|(strip, i)| strip[i].kind == crate::controls::Strip::Segments && strip.len() > 2)).cloned();
    let once = seen.iter().filter(|h| crate::controls::strip_of(h).is_some()).count();
    let strips = seen.iter().filter_map(|h| crate::controls::strip_of(h).map(|(strip, i)| strip[i].strip)).collect::<std::collections::HashSet<_>>().len();
    check("a round of Tab stops once in each strip", once > 0 && once == strips);
    if let Some(at) = segments {
        let _ = window.update(cx, |_, window, cx| window.focus(&at, cx));
        send(cx, vec![]);
        let group = |cx: &mut gpui::AsyncApp| window.update(cx, |s, _, _| s.task_group).ok();
        let (was, start) = (group(cx), in_strip(cx));
        key(cx, "right");
        let moved = in_strip(cx);
        let kept = group(cx) == was;
        key(cx, "end");
        key(cx, "right");
        let last = in_strip(cx);
        key(cx, "home");
        let first = in_strip(cx);
        check(
            "in a strip Right moves the ring and chooses nothing, and End and Home stop at its ends",
            matches!((start, moved, last, first), (Some((s, i, n, e)), Some((s2, i2, ..)), Some((s3, i3, ..)), Some((s4, 0, ..))) if i == e && s2 == s && i2 == i + 1 && s3 == s && i3 == n - 1 && s4 == s) && kept,
        );
        key(cx, "right");
        key(cx, "enter");
        send(cx, vec![]);
        check("Return on a segment chooses it", group(cx) != was);
        key(cx, "tab");
        check("Tab from inside a strip leaves the strip", in_strip(cx).map(|m| m.0) != start.map(|m| m.0));
        let _ = window.update(cx, |s, _, cx| {
            if let Some(was) = was {
                s.task_group = was;
            }
            cx.notify();
        });
        send(cx, vec![]);
    } else {
        check("the Tasks page has a segmented control in its Tab round", false);
    }
    let _ = window.update(cx, |s, window, cx| {
        window.blur(cx);
        s.board_cursor = None;
        s.go(Page::Review, cx);
    });
    send(cx, vec![]);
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
    // The viewer draws a box's picture from the bytes that were checked, so that is what is asked for.
    let loaded = |cx: &mut gpui::AsyncApp| {
        cx.update_window(any, |_, window, cx| {
            window.draw(cx).clear(cx);
            crate::picture::picture(&redrawn).ok().and_then(|p| p.decoded(cx)).and_then(Result::ok).map(|image| image.size(0))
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
    // A picture the window must not decode: a real PNG made 17 MiB long, which a decoder that
    // was handed it would read whole. The viewer says why in its place and decodes nothing, and
    // the good picture opened after it is drawn.
    {
        let folder = std::env::temp_dir().join(format!("coop-gui-bounds-{}", std::process::id()));
        let _ = std::fs::create_dir_all(&folder);
        let (long, good) = (folder.join("long.png"), folder.join("good.png"));
        let _ = image::RgbaImage::new(24, 12).save(&good);
        let mut bytes = std::fs::read(&good).unwrap_or_default();
        bytes.resize(17 << 20, 0);
        let _ = std::fs::write(&long, &bytes);
        let decoded = |cx: &mut gpui::AsyncApp, file: &std::path::Path| {
            cx.update_window(any, |_, window, cx| {
                window.draw(cx).clear(cx);
                crate::picture::picture(file).ok().and_then(|p| p.decoded(cx)).and_then(Result::ok).map(|image| image.size(0))
            })
            .ok()
            .flatten()
            .map(|size| (i32::from(size.width), i32::from(size.height)))
        };
        // Whether GPUI was handed the file to decode. Asking for a picture starts its decoding, so
        // this only looks, which GPUI allows in a build with its test support.
        #[cfg(feature = "shots")]
        let handed = |cx: &mut gpui::AsyncApp, file: &std::path::Path| {
            let source = gpui::Resource::Path(file.to_path_buf().into());
            // By its path, as a picture the person chose is, or by its checked bytes.
            cx.update(|cx| cx.has_asset::<gpui::ImgResourceLoader>(&source) || crate::picture::picture(file).is_ok_and(|p| p.handed(cx)))
        };
        #[cfg(not(feature = "shots"))]
        let handed = |_: &mut gpui::AsyncApp, _: &std::path::Path| false;
        let open = long.to_string_lossy().into_owned();
        let _ = window.update(cx, |shell, _, cx| shell.open_lightbox(vec![open], 0, cx));
        let mut read = false;
        for _ in 0..6 {
            let _ = cx.update_window(any, |_, window, cx| window.draw(cx).clear(cx));
            read |= handed(cx, &long);
            cx.background_executor().timer(Duration::from_millis(50)).await;
        }
        let why = crate::picture::check(&long).err().map(|why| why.reason());
        check("a picture file over 16 MiB is not decoded by the viewer, which says it is too large", !read && why == Some("Picture too large to show"));
        // The same file opened as one the person chose is handed over: their pictures have no limit.
        let open = long.to_string_lossy().into_owned();
        let _ = window.update(cx, |shell, _, cx| {
            shell.close_lightbox(cx);
            shell.open_own_pictures(vec![open], 0, cx)
        });
        let mut own = false;
        for _ in 0..6 {
            let _ = cx.update_window(any, |_, window, cx| window.draw(cx).clear(cx));
            own |= handed(cx, &long);
        }
        check("a picture the person chose is shown whatever its size", own || cfg!(not(feature = "shots")));
        let open = good.to_string_lossy().into_owned();
        let _ = window.update(cx, |shell, _, cx| {
            shell.close_lightbox(cx);
            shell.open_lightbox(vec![open], 0, cx)
        });
        let mut shown = false;
        for _ in 0..6 {
            let _ = cx.update_window(any, |_, window, cx| window.draw(cx).clear(cx));
            shown |= handed(cx, &good);
        }
        let drawn = draw_until(any, cx, "the good picture is decoded", |cx| decoded(cx, &good) == Some((24, 12))).await;
        check("a good picture opened after a refused one is drawn", drawn && (shown || cfg!(not(feature = "shots"))));
        let _ = window.update(cx, |shell, _, cx| shell.close_lightbox(cx));
        let _ = std::fs::remove_dir_all(&folder);
    }
    // An agent's offers. Their words come from the agent and from task titles a box wrote: a
    // character that hides or reorders text shows as its code, in the label and in the reason.
    {
        // The simulation is put back as it was after these checks: later ones read it.
        let before = window.update(cx, |shell, _, _| shell.shared().world.lock().unwrap().projects.clone()).unwrap_or_default();
        let named = window
            .update(cx, |shell, _, _| {
                let mut named = None;
                shell.shared().update(|w| {
                    let Some(p) = w.projects.iter_mut().find(|p| p.tasks.iter().any(|t| t.state == model::TaskState::Todo)) else { return };
                    let Some(t) = p.tasks.iter_mut().find(|t| t.state == model::TaskState::Todo) else { return };
                    t.title = "Fix \u{202e}gnp.exe\u{200b} now".into();
                    named = Some((p.path.clone(), t.id.clone()));
                });
                named
            })
            .ok()
            .flatten();
        let _ = cx.update_window(any, |_, window, cx| window.draw(cx).clear(cx));
        let looks = window
            .update(cx, |shell, _, _| {
                let Some((dir, id)) = &named else { return Vec::new() };
                [("run", id.clone()), ("task", "Rename \u{202e}txt.exe\u{2066} and \u{feff}go".to_string()), ("review", "no\u{200d}fork\u{202e}".to_string()), ("merge", "plain-name".to_string())]
                    .into_iter()
                    .map(|(kind, about)| {
                        let look = shell.offer_look(usize::MAX, dir, kind, &about, false);
                        format!("{}|{}", look.shown, look.why_not.unwrap_or_default())
                    })
                    .collect()
            })
            .unwrap_or_default();
        println!("     offer words: {looks:?}");
        check(
            "an offer's label and reason show hidden characters as their codes",
            looks.len() == 4
                && looks.iter().all(|l| !l.chars().any(model::hidden_char))
                && looks[0].starts_with("\"Fix <U+202E>gnp.exe<U+200B> now\"|")
                && looks[1] == "Rename <U+202E>txt.exe<U+2066> and <U+FEFF>go|"
                && looks[2].starts_with("no<U+200D>fork<U+202E>|") && looks[2].contains("has no fork named no<U+200D>fork<U+202E>.")
                && looks[3].starts_with("plain-name|"),
        );
        let _ = window.update(cx, |shell, _, _| shell.shared().update(|w| w.projects = before));
        let _ = cx.update_window(any, |_, window, cx| window.draw(cx).clear(cx));
    }
    // A `decide` button answers the question that was open when its message arrived. Once the
    // task asks another, the old button sends nothing and says so; after the app starts again it
    // still answers its own question and no later one.
    {
        // The simulation is put back as it was after these checks: later ones count its decisions.
        let before = window
            .update(cx, |shell, _, _| {
                let w = shell.shared().world.lock().unwrap();
                (w.projects.clone(), w.needs.clone())
            })
            .unwrap_or_default();
        let asks = |w: &mut model::World, question: &str| {
            let p = w.projects.iter_mut().find(|p| p.tasks.iter().any(|t| t.state == model::TaskState::Blocked))?;
            let t = p.tasks.iter_mut().find(|t| t.state == model::TaskState::Blocked)?;
            t.more.decision = Some(std::sync::Arc::new(model::OpenDecision { question: question.into(), ..Default::default() }));
            Some((p.path.clone(), p.name.clone(), t.id.clone()))
        };
        let blocked = |cx: &mut gpui::AsyncApp, project: &str, id: &str| {
            window
                .update(cx, |shell, _, _| shell.shared().world.lock().unwrap().project(project).and_then(|p| p.find_task(id)).is_some_and(|t| t.state == model::TaskState::Blocked))
                .unwrap_or(false)
        };
        let named = window
            .update(cx, |shell, _, _| {
                let mut named = None;
                shell.shared().update(|w| named = asks(w, "Keep the old export columns?"));
                named
            })
            .ok()
            .flatten();
        // The conversation's file, as the app keeps one for each: what an offer is bound to is in it.
        let folder = std::env::temp_dir().join(format!("coop-gui-decides-{}", std::process::id()));
        let mut held = None;
        if let Some((dir, project, id)) = named {
            use crate::ui::Decide;
            let about = format!("{id} Yes");
            let offer = format!("One answer fits.\n\n```actions\ndecide {about}\n```");
            let spec = || acp::Spec { dir: dir.clone(), file: folder.join("thread.json").to_string_lossy().into_owned(), ..Default::default() };
            let thread = acp::Thread::open(spec());
            thread.push(acp::Item::You("What does it wait for?".into()));
            thread.push(acp::Item::Agent(offer.clone()));
            // The offer is the second block of its message.
            let part = 1000;
            let place = (project.clone(), id.clone());
            held = Some((place.clone(), window.update(cx, |shell, _, _| shell.threads.insert(place.clone(), thread.clone())).ok().flatten()));
            // A frame binds the offer of the agent's newest answer to the question open then,
            // though the conversation is not on screen and no button was drawn.
            let _ = cx.update_window(any, |_, window, cx| window.draw(cx).clear(cx));
            let old = (thread.key(), 1, part);
            let (first, pressed) = window
                .update(cx, |shell, _, cx| {
                    let look = shell.offer_look(old.0, &dir, "decide", &about, false);
                    let asked = look.question.clone().unwrap_or_default();
                    let first = look.why_not.is_none() && asked.contains("Keep the old export columns?") && thread.decide(1, part, &asked, false) == Some(true);
                    shell.shared().update(|w| _ = asks(w, "Delete the customers table?"));
                    let shared = shell.shared().clone();
                    shell.note_offers(&shared.world.lock().unwrap());
                    shell.toast = None;
                    shell.take_offer(old, &dir, "decide", &about, cx);
                    let now = shell.offer_look(old.0, &dir, "decide", &about, false).question.unwrap_or_default();
                    let stale = shell.decide_bind(old, &now) == Decide::Earlier;
                    (
                        first,
                        stale
                            && !shell.offers_taken.contains_key(&old)
                            && shell.toast.as_ref().is_some_and(|t| t.text.contains("earlier question")),
                    )
                })
                .unwrap_or_default();
            check("a decide button is bound to the question open when its message arrived, also off screen", first);
            check("a decide button bound to an earlier question answers nothing and says so", first && pressed && blocked(cx, &project, &id));
            // An offer first seen after the person wrote again: nobody can say which question it
            // was written for, so it answers nothing.
            thread.push(acp::Item::You("Go on".into()));
            thread.push(acp::Item::Agent(offer.clone()));
            thread.push(acp::Item::You("And then?".into()));
            let later = (thread.key(), 3, part);
            let _ = cx.update_window(any, |_, window, cx| window.draw(cx).clear(cx));
            let old_message = window
                .update(cx, |shell, _, cx| {
                    let now = shell.offer_look(later.0, &dir, "decide", &about, false).question.unwrap_or_default();
                    shell.toast = None;
                    shell.take_offer(later, &dir, "decide", &about, cx);
                    let unbound = !shell.offers_taken.contains_key(&later)
                        && shell.toast.as_ref().is_some_and(|t| t.text.contains("earlier message"));
                    // Drawing it binds nothing either, so a second press does no more than the first.
                    let seen = shell.decide_bind(later, &now) == Decide::Old && shell.decide_bind(later, &now) == Decide::Old;
                    shell.toast = None;
                    shell.take_offer(later, &dir, "decide", &about, cx);
                    unbound
                        && seen
                        && !shell.offers_taken.contains_key(&later)
                        && shell.toast.as_ref().is_some_and(|t| t.text.contains("earlier message"))
                })
                .unwrap_or(false);
            check("a decide button in a message that was not the newest when first seen answers nothing", old_message && blocked(cx, &project, &id));
            // The agent answers again, with a button for the question open now. Then the app
            // starts again: the conversation is read back from its file.
            thread.push(acp::Item::Agent(offer.clone()));
            let _ = cx.update_window(any, |_, window, cx| window.draw(cx).clear(cx));
            acp::finish_saves(Duration::from_secs(5));
            let back = acp::Thread::open(spec());
            let _ = window.update(cx, |shell, _, _| shell.threads.insert(place.clone(), back.clone()));
            let _ = cx.update_window(any, |_, window, cx| window.draw(cx).clear(cx));
            let (old, later) = ((back.key(), 1, part), (back.key(), 3, part));
            let restarted = window
                .update(cx, |shell, _, cx| {
                    let now = shell.offer_look(old.0, &dir, "decide", &about, false).question.unwrap_or_default();
                    // The later question is open: the button of the first one still answers nothing.
                    shell.toast = None;
                    shell.take_offer(old, &dir, "decide", &about, cx);
                    let stale = shell.decide_bind(old, &now) == Decide::Earlier
                        && !shell.offers_taken.contains_key(&old)
                        && shell.toast.as_ref().is_some_and(|t| t.text.contains("earlier question"));
                    let unknown = shell.decide_bind(later, &now) == Decide::Old;
                    stale && unknown && back.items().len() == 6 && shell.decide_bind((back.key(), 5, part), &now) == Decide::Current
                })
                .unwrap_or(false);
            check("after a restart a decide button for an earlier question still answers nothing", restarted && blocked(cx, &project, &id));
            // The task waits on the button's own question again, as when the app was only closed
            // and opened: the button answers it.
            let _ = window.update(cx, |shell, _, cx| {
                shell.shared().update(|w| _ = asks(w, "Keep the old export columns?"));
                let shared = shell.shared().clone();
                shell.note_offers(&shared.world.lock().unwrap());
                shell.toast = None;
                let look = shell.offer_look(old.0, &dir, "decide", &about, false);
                if look.question.as_ref().is_some_and(|q| shell.decide_bind(old, q) == Decide::Current) {
                    shell.take_offer(old, &dir, "decide", &about, cx);
                }
            });
            let answered =
                window.update(cx, |shell, _, _| shell.offers_taken.contains_key(&old)).unwrap_or(false) && !blocked(cx, &project, &id);
            check("after a restart a decide button whose question is still the open one answers it", answered);
            // The task waits again, on a new question, and the agent offers an answer to it: the
            // button is bound when its message arrives, and a press answers the question.
            let again = window
                .update(cx, |shell, _, _| {
                    let mut again = None;
                    shell.shared().update(|w| {
                        (w.projects, w.needs) = before.clone();
                        again = asks(w, "Drop the legacy import?");
                    });
                    again
                })
                .ok()
                .flatten();
            back.push(acp::Item::You("One more".into()));
            back.push(acp::Item::Agent(offer.clone()));
            let new = (back.key(), 7, part);
            let _ = cx.update_window(any, |_, window, cx| window.draw(cx).clear(cx));
            let fresh = window
                .update(cx, |shell, _, cx| {
                    shell.toast = None;
                    let look = shell.offer_look(new.0, &dir, "decide", &about, false);
                    let bound = look.why_not.is_none() && look.question.as_ref().is_some_and(|q| q.contains("Drop the legacy import?") && shell.decide_bind(new, q) == Decide::Current);
                    shell.take_offer(new, &dir, "decide", &about, cx);
                    bound && shell.offers_taken.contains_key(&new) && shell.toast.as_ref().is_none_or(|t| !t.text.contains("earlier"))
                })
                .unwrap_or(false);
            let same_task = again.as_ref().is_some_and(|(_, p, i)| *p == project && *i == id);
            check("a decide button bound to the open question answers it when pressed", same_task && fresh && !blocked(cx, &project, &id));
            let _ = window.update(cx, |shell, _, _| shell.offers_taken.retain(|key, _| key.0 != old.0));
            let _ = window.update(cx, |shell, _, _| shell.toast = None);
        } else {
            check("the simulated queue has a blocked task to answer", false);
        }
        let _ = window.update(cx, |shell, _, cx| {
            shell.shared().update(|w| (w.projects, w.needs) = before);
            if let Some((place, was)) = held.take() {
                match was {
                    Some(was) => _ = shell.threads.insert(place, was),
                    None => _ = shell.threads.remove(&place),
                }
            }
            let _ = std::fs::remove_dir_all(&folder);
            shell.refresh_for_test(cx);
        });
        let _ = cx.update_window(any, |_, window, cx| window.draw(cx).clear(cx));
    }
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
            model::Artifact::read(path.to_string_lossy())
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
    let damaged = named("v3.png");
    for p in [&before, &first, &second] {
        let _ = image::RgbaImage::new(8, 8).save(p);
    }
    // A good header with the rest cut off.
    let _ = std::fs::read(&first).and_then(|whole| std::fs::write(&damaged, &whole[..40.min(whole.len())]));
    let marked = |cx: &mut gpui::AsyncApp, p: &str| {
        window.update(cx, |shell, _, _| model::shot_key(p).is_some_and(|k| shell.seen.contains(&k))).unwrap_or(false)
    };
    // A mark waits for the picture to decode off the window's thread.
    let decoded = Duration::from_millis(400);
    let broken = vec![damaged.clone()];
    let _ = window.update(cx, |shell, _, cx| {
        shell.close_lightbox(cx);
        shell.open_lightbox(broken, 0, cx);
    });
    cx.background_executor().timer(decoded).await;
    check("opening a damaged picture does not mark it seen", !marked(cx, &damaged));
    let set = vec![before.clone(), first.clone(), second.clone()];
    let _ = window.update(cx, |shell, _, cx| {
        shell.close_lightbox(cx);
        shell.open_lightbox(set, 1, cx);
    });
    cx.background_executor().timer(decoded).await;
    check("opening a picture marks it seen, and only it", marked(cx, &first) && !marked(cx, &before) && !marked(cx, &second));
    let _ = window.update(cx, |shell, _, cx| shell.lightbox_compare(cx));
    cx.background_executor().timer(decoded).await;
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
    let _ = image::RgbaImage::new(8, 8).save(&picture);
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
                    && !shell.offers_taken.contains_key(&key)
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
        // A task whose pictures were all opened in the viewer stays in the Screens view for the
        // visit, and leaves when its card is dismissed.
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
        let every = picture.to_string_lossy().into_owned();
        let _ = window.update(cx, |shell, _, cx| shell.open_screen(&project, &id, vec![every], 0, cx));
        cx.background_executor().timer(decoded).await;
        let _ = cx.update_window(any, |_, window, cx| window.draw(cx).clear(cx));
        let opened = window.update(cx, |shell, _, _| key.as_ref().is_some_and(|k| shell.seen.contains(k))).unwrap_or(false);
        let stays = opened && listed(cx);
        let _ = window.update(cx, |shell, _, cx| shell.close_lightbox(cx));
        let _ = cx.update_window(any, |_, window, cx| window.draw(cx).clear(cx));
        let after = listed(cx);
        check("a task whose screenshots were all opened stays on the Screens view after the viewer closes", stays && after);
        press_drawn(cx, "screens dismiss").await;
        check("Hide takes a task whose screenshots were all opened off the Screens view", after && !listed(cx));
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
                    && text.contains("[@area 10,10–40,30 of v1.png]: the chip is cut off")
                    && text.contains("[@area 10,10–40,30 of v1-2.png]: the chip is cut off")
                    && shell.agent_files.len() == 2
                    // The viewer stays open and says where the comment waits.
                    && shell.lightbox.as_ref().is_some_and(|v| v.notes == 1 && v.mark.is_none())
            })
            .unwrap_or(false);
        check("a comment from the Screens view goes to the Super Agent, names its task, and same-named pictures both attach", sent);
        let _ = window.update(cx, |shell, _, cx| {
            shell.close_lightbox(cx);
            shell.agent_input.update(cx, |i, cx| i.set_text("", cx));
            shell.agent_files.clear();
            shell.switch_agent(None, cx);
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
        // A picked card's × is a Tab stop, and Return on it takes that task out as a click does.
        let _ = window.update(cx, |shell, window, cx| {
            shell.pick_task(&todo[0].0, &todo[0].1, cx);
            shell.pick_task(&todo[1].0, &todo[1].1, cx);
            window.blur(cx);
        });
        send(cx, vec![]);
        let reached = tab_to(cx, "shift-tab", "Unpick");
        // The focused control's tooltip waits as the pointer's does: not at once, then its text.
        let early = window.update(cx, |shell, _, _| shell.focus_rested()).unwrap_or(true);
        let late = window
            .update(cx, |shell, window, _| {
                shell.rest();
                shell.focus_tip(window).filter(|_| shell.focus_rested()).map(|(text, _)| text.to_string())
            })
            .ok()
            .flatten();
        // The keys line is drawn while the keyboard is in use, for what has the keyboard.
        check(
            "the keys line is drawn while the keyboard is in use, for the Tasks page",
            window
                .update(cx, |shell, _, _| {
                    // The line is off unless the person turns it on in Settings.
                    let off = shell.keys_strip().is_none();
                    shell.preferences.show_keys = true;
                    let on = shell.keys_strip().is_some() && matches!(shell.key_place(), crate::keys::Place::Board | crate::keys::Place::Task);
                    shell.preferences.show_keys = false;
                    off && on
                })
                .unwrap_or(false),
        );
        check(
            "the keyboard's tooltip shows after a rest, not before",
            reached && !early && late.as_deref() == Some("Takes the task out of the selection"),
        );
        key(cx, "enter");
        // As a click does: the one task left is no longer a selection, it is the open task.
        check(
            "Shift-Tab reaches a picked card's × and Return takes that task out",
            reached && window.update(cx, |shell, _, _| shell.picked.is_empty() && shell.task.as_ref() == Some(&todo[0])).unwrap_or(false),
        );
        let _ = window.update(cx, |shell, _, cx| shell.close_task(cx));
        send(cx, vec![]);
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
                let other = shell.thread_input.read(cx).text();
                shell.open_task(&todo[0].0, &todo[0].1, cx);
                let back = shell.thread_input.read(cx).text();
                shell.thread_input.update(cx, |i, cx| i.set_text("", cx));
                shell.close_task(cx);
                (other, back)
            })
            .unwrap_or_default();
        check("an unsent message waits for its task", kept == (String::new(), "half a thought".to_string()));
        // Delete asks in the shared confirm card: Cancel takes the keyboard, so Return keeps the
        // task; Escape closes the card and keeps the selection; the danger button deletes.
        let asking = |window: &gpui::WindowHandle<ui::Shell>, cx: &mut gpui::AsyncApp| {
            window.update(cx, |s, w, _| (s.confirm_delete.tasks().iter().map(|(p, id, _)| (p.clone(), id.clone())).collect::<Vec<_>>(), s.confirm_focus.is_focused(w))).unwrap_or_default()
        };
        let _ = window.update(cx, |shell, _, cx| {
            shell.open_task(&todo[0].0, &todo[0].1, cx);
            shell.toggle_run_menu("task-run", "", cx);
        });
        let pressed = press_drawn(cx, "run menu delete").await;
        check("a task's Delete asks in the confirm card with Cancel focused", pressed && asking(&window, cx) == (vec![todo[0].clone()], true));
        key(cx, "enter");
        let kept = window
            .update(cx, |s, _, _| {
                s.confirm_delete.is_empty() && s.shared().world.lock().is_ok_and(|w| w.project(&todo[0].0).is_some_and(|p| p.find_task(&todo[0].1).is_some()))
            })
            .unwrap_or(false);
        check("Return on the delete question's Cancel keeps the task", kept);
        let _ = window.update(cx, |shell, _, cx| {
            shell.pick_task(&todo[1].0, &todo[1].1, cx);
            shell.toggle_run_menu("picked-run", "", cx);
        });
        let pressed = press_drawn(cx, "picked menu delete").await;
        check("Delete on two picked tasks asks once, for both", pressed && asking(&window, cx) == (todo.clone(), true));
        key(cx, "escape");
        check(
            "Escape closes the delete question and keeps the selection",
            window.update(cx, |s, _, _| s.confirm_delete.is_empty() && s.picked == todo).unwrap_or(false),
        );
        let _ = window.update(cx, |shell, _, cx| {
            shell.toast = None;
            shell.toggle_run_menu("picked-run", "", cx);
        });
        let asked = press_drawn(cx, "picked menu delete").await;
        let deleted = asked && press_drawn(cx, "delete go").await;
        check(
            "the delete question's danger button deletes the picked tasks",
            deleted
                && window
                    .update(cx, |s, _, _| s.confirm_delete.is_empty() && s.toast.as_ref().is_some_and(|t| t.text.contains("would delete 2 tasks")))
                    .unwrap_or(false),
        );
        let _ = window.update(cx, |shell, _, cx| {
            shell.toast = None;
            shell.clear_picked(cx);
        });
        send(cx, vec![]);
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
        let _ = window.update(cx, |s, _, cx| s.open_task(&todo[0].0, &todo[0].1, cx));
        for action in ["enter", "escape", "delete cancel", "delete go"] {
            let asked = press_drawn(cx, "idea menu").await && press_drawn(cx, "idea delete").await;
            let focused = window.update(cx, |s, w, _| matches!(s.confirm_delete, model::DeleteRequest::Idea(_)) && s.confirm_focus.is_focused(w)).unwrap_or(false);
            let pressed = if action.starts_with("delete") {
                press_drawn(cx, action).await
            } else {
                key(cx, action);
                true
            };
            let closed = window.update(cx, |s, _, _| {
                s.confirm_delete.is_empty() && (action != "delete go" || s.toast.as_ref().is_some_and(|t| t.text.contains("would delete this idea")))
            }).unwrap_or(false);
            check(&format!("backlog Delete focuses Cancel and handles {action}"), asked && focused && pressed && closed && places(&window, cx) == vec![(true, false); 2]);
        }
        let moved = press_drawn(cx, "promote idea").await;
        check("Move to Todo still promotes one idea in one click", moved && places(&window, cx) == vec![(false, true), (true, false)]);
        let _ = window.update(cx, |s, _, cx| {
            s.close_task(cx);
            s.park(&todo[0].0, &todo[0].1, cx);
        });
        let _ = window.update(cx, |shell, _, cx| {
            shell.pick_task(&todo[0].0, &todo[0].1, cx);
            shell.pick_task(&todo[1].0, &todo[1].1, cx);
            // Dropping one picked card on Todo takes the other with it.
            shell.drop_card(&todo[0].0, &todo[0].1, false, cx);
        });
        check("a picked card dropped on todo takes the selection with it", places(&window, cx) == vec![(false, true); 2]);
        // A task picked with an idea cannot run, so the footer shows the moves themselves: Move to
        // backlog is pressed where it is drawn, with no menu opened.
        let _ = window.update(cx, |shell, _, cx| {
            shell.park(&todo[0].0, &todo[0].1, cx);
            shell.open_task(&todo[0].0, &todo[0].1, cx);
            shell.pick_task(&todo[1].0, &todo[1].1, cx);
        });
        let _ = crate::controls::take_place("picked to backlog");
        send(cx, Vec::new());
        match crate::controls::take_place("picked to backlog").map(|b| b.center()) {
            Some(at) => click(cx, f32::from(at.x), f32::from(at.y)),
            None => println!("      the mixed selection's Move to backlog was not drawn"),
        }
        let mixed = places(&window, cx) == vec![(true, false); 2];
        if !mixed {
            println!("      after Move to backlog: {:?}", places(&window, cx));
        }
        check("a task picked with an idea shows Move to backlog as a button, which moves both", mixed);
        let _ = window.update(cx, |shell, _, cx| {
            shell.pick_task(&todo[0].0, &todo[0].1, cx);
            shell.pick_task(&todo[1].0, &todo[1].1, cx);
            shell.drop_card(&todo[0].0, &todo[0].1, false, cx);
        });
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
    // Escape closes one layer at a time, the front first, and the viewer last.
    key(cx, "escape");
    let one = window.update(cx, |shell, _, _| shell.lightbox.as_ref().map(|v| (v.other, v.picking))).ok().flatten();
    check("escape in a comparison goes back to one picture", one == Some((None, false)));
    let _ = window.update(cx, |shell, _, cx| shell.lightbox_compare(cx));
    key(cx, "escape");
    let one = window.update(cx, |shell, _, _| shell.lightbox.as_ref().map(|v| (v.other, v.picking))).ok().flatten();
    check("escape in the Compare with picker closes only the picker", one == Some((None, false)));
    let _ = window.update(cx, |shell, _, cx| shell.lightbox_zoom(2.0, cx));
    key(cx, "escape");
    let fit = window.update(cx, |shell, _, _| shell.lightbox.as_ref().map(|v| v.zoom)).ok().flatten();
    check("escape on a zoomed picture fits it", fit == Some(1.0));
    let _ = window.update(cx, |shell, _, cx| {
        if let Some(view) = shell.lightbox.as_mut() {
            view.about = Some((false, "atlas-api".into(), "x".into()));
            view.noting = true;
            view.mark = Some((10., 10., 40., 30.));
        }
        shell.shot_input.update(cx, |i, cx| i.set_text("the chip is cut off", cx));
    });
    key(cx, "escape");
    let asked = window.update(cx, |shell, _, cx| {
        shell.lightbox.as_ref().is_some_and(|v| v.asking == Some(false) && v.mark.is_some()) && shell.shot_input.read(cx).text() == "the chip is cut off"
    });
    check("escape over a typed comment asks before it drops it", asked.unwrap_or(false));
    // The question is the shared confirm card with Cancel focused: Return keeps the comment.
    send(cx, vec![]);
    let focused = window.update(cx, |shell, w, _| shell.confirm_focus.is_focused(w)).unwrap_or(false);
    key(cx, "enter");
    let kept = window.update(cx, |shell, _, cx| {
        shell.lightbox.as_ref().is_some_and(|v| v.asking.is_none() && v.mark.is_some()) && shell.shot_input.read(cx).text() == "the chip is cut off"
    });
    check("the viewer's discard question focuses Cancel, and Return keeps the comment", focused && kept.unwrap_or(false));
    key(cx, "escape");
    key(cx, "escape");
    let kept = window.update(cx, |shell, _, cx| {
        shell.lightbox.as_ref().is_some_and(|v| v.asking.is_none() && v.mark.is_some()) && !shell.shot_input.read(cx).text().is_empty()
    });
    check("escape on that question keeps the comment", kept.unwrap_or(false));
    let _ = window.update(cx, |shell, _, cx| shell.press_lightbox_close(cx));
    let asked = window.update(cx, |shell, _, _| shell.lightbox.as_ref().is_some_and(|v| v.asking == Some(true)));
    check("the close button asks before it drops a typed comment", asked.unwrap_or(false));
    let pressed = press_drawn(cx, "shot note discard").await;
    let gone = window.update(cx, |shell, _, cx| shell.lightbox.is_none() && shell.shot_input.read(cx).text().is_empty());
    check("the card's Discard comment drops the comment and closes the viewer", pressed && gone.unwrap_or(false));
    // The common case: Escape with the cursor still in the comment's field, which takes the key
    // before the shell. With text it asks and keeps the text; empty, it closes the box at once.
    let note_in_field = |cx: &mut gpui::AsyncApp, text: &'static str| {
        let _ = window.update(cx, |shell, _, cx| {
            shell.open_lightbox(vec!["/x/after-login.png".into(), "/x/other.png".into()], 0, cx);
            if let Some(view) = shell.lightbox.as_mut() {
                view.about = Some((false, "atlas-api".into(), "x".into()));
                view.noting = true;
                view.mark = Some((10., 10., 40., 30.));
            }
            shell.shot_input.update(cx, |i, cx| i.set_text(text, cx));
        });
        send(cx, vec![]);
        let _ = window.update(cx, |shell, window, cx| window.focus(&gpui::Focusable::focus_handle(shell.shot_input.read(cx), cx), cx));
        send(cx, vec![]);
        let focused = window.update(cx, |shell, window, cx| gpui::Focusable::focus_handle(shell.shot_input.read(cx), cx).is_focused(window));
        key(cx, "escape");
        focused.unwrap_or(false)
    };
    let focused = note_in_field(cx, "the chip is cut off");
    let asked = window.update(cx, |shell, _, cx| {
        shell.lightbox.as_ref().is_some_and(|v| v.asking == Some(false) && v.mark.is_some()) && shell.shot_input.read(cx).text() == "the chip is cut off"
    });
    check("escape in the comment's field over typed text asks and keeps the text", focused && asked.unwrap_or(false));
    let _ = window.update(cx, |shell, _, cx| shell.discard_shot_note(cx));
    // Cancel gives the keyboard back to the field, so typing goes on where it stopped: by Return
    // on the focused Cancel, and by Escape on the question.
    let type_in = |cx: &mut gpui::AsyncApp, text: &str| {
        for c in text.chars() {
            let _ = cx.update_window(any, |_, window, cx| {
                window.dispatch_keystroke(Keystroke { modifiers: Modifiers::default(), key: c.to_string(), key_char: Some(c.to_string()) }, cx);
            });
        }
    };
    let typed_on = note_in_field(cx, "") && {
        let _ = window.update(cx, |shell, _, _| {
            if let Some(view) = shell.lightbox.as_mut() {
                view.mark = Some((10., 10., 40., 30.));
            }
        });
        send(cx, vec![]);
        let _ = window.update(cx, |shell, window, cx| window.focus(&gpui::Focusable::focus_handle(shell.shot_input.read(cx), cx), cx));
        send(cx, vec![]);
        type_in(cx, "cut");
        key(cx, "escape");
        send(cx, vec![]);
        key(cx, "enter");
        send(cx, vec![]);
        type_in(cx, "s");
        key(cx, "escape");
        send(cx, vec![]);
        key(cx, "escape");
        send(cx, vec![]);
        type_in(cx, "!");
        window
            .update(cx, |shell, window, cx| {
                shell.lightbox.as_ref().is_some_and(|v| v.asking.is_none() && v.mark.is_some())
                    && shell.shot_input.read(cx).text() == "cuts!"
                    && gpui::Focusable::focus_handle(shell.shot_input.read(cx), cx).is_focused(window)
            })
            .unwrap_or(false)
    };
    check("Cancel on the comment's question puts the cursor back in its field", typed_on);
    let _ = window.update(cx, |shell, _, cx| shell.discard_shot_note(cx));
    let focused = note_in_field(cx, "");
    let closed = window.update(cx, |shell, _, _| shell.lightbox.as_ref().is_some_and(|v| v.asking.is_none() && v.mark.is_none()));
    check("escape in an empty comment's field closes its box at once", focused && closed.unwrap_or(false));
    // A click on a marked change opens the comment form with its box on that change; a click
    // beside it does not; Return does the same for the change the arrows went to.
    let pair = std::env::temp_dir().join(format!("coop-gui-change-{}/screenshots/card", std::process::id()));
    let _ = std::fs::create_dir_all(&pair);
    let (before, after) = (pair.join("before.png"), pair.join("v1.png"));
    let mut picture = image::RgbaImage::from_pixel(400, 240, image::Rgba([20, 20, 24, 255]));
    let _ = picture.save(&before);
    for (x, y) in (120..200).flat_map(|x| (80..120).map(move |y| (x, y))) {
        picture.put_pixel(x, y, image::Rgba([240, 240, 240, 255]));
    }
    let _ = picture.save(&after);
    let _ = window.update(cx, |shell, _, cx| {
        shell.close_lightbox(cx);
        shell.open_lightbox(vec![before.to_string_lossy().into_owned(), after.to_string_lossy().into_owned()], 1, cx);
        if let Some(view) = shell.lightbox.as_mut() {
            view.about = Some((false, "atlas-api".into(), "x".into()));
        }
        shell.lightbox_compare(cx);
    });
    let region = |cx: &mut gpui::AsyncApp| {
        window
            .update(cx, |shell, _, _| {
                let d = shell.lightbox.as_ref()?.diff.as_ref()?;
                d.result.as_ref()?.as_ref().ok()?.regions.first().copied()
            })
            .ok()
            .flatten()
    };
    draw_until(any, cx, "the two pictures are compared", |cx| region(cx).is_some()).await;
    let boxed = drawn_box(any, cx, "change box 0").await;
    let on_change = |cx: &mut gpui::AsyncApp| {
        let want = region(cx).map(|(x, y, w, h)| (x as f32, y as f32, (x + w) as f32, (y + h) as f32));
        window
            .update(cx, |shell, window, cx| {
                let view = shell.lightbox.as_ref()?;
                let focused = gpui::Focusable::focus_handle(shell.shot_input.read(cx), cx).is_focused(window);
                Some(view.noting && view.mark.is_some() && view.mark == want && view.change == Some(0) && focused)
            })
            .ok()
            .flatten()
            .unwrap_or(false)
    };
    let clear = |cx: &mut gpui::AsyncApp| {
        let _ = window.update(cx, |shell, window, cx| {
            if let Some(view) = shell.lightbox.as_mut() {
                (view.noting, view.mark, view.change) = (false, None, None);
            }
            window.blur(cx);
            cx.notify();
        });
        send(cx, vec![]);
    };
    if let Some(b) = boxed {
        // Left of the outline, on the picture's unchanged part.
        click(cx, f32::from(b.left()) - 12.0, f32::from(b.center().y));
        let beside = window.update(cx, |shell, _, _| shell.lightbox.as_ref().is_some_and(|v| !v.noting && v.mark.is_none())).unwrap_or(false);
        click(cx, f32::from(b.center().x), f32::from(b.center().y));
        let clicked = on_change(cx);
        clear(cx);
        let _ = window.update(cx, |shell, window, cx| shell.lightbox_change(1, window, cx));
        key(cx, "enter");
        let keyed = on_change(cx);
        check("a click on a marked change opens the comment form on it, and Return on the chosen one", beside && clicked && keyed);
        if !(beside && clicked && keyed) {
            println!("     beside {beside}, clicked {clicked}, Return {keyed}");
        }
    } else {
        check("a compared pair draws its change box", false);
    }
    let _ = window.update(cx, |shell, _, cx| shell.discard_shot_note(cx));
    let _ = std::fs::remove_dir_all(pair.ancestors().nth(2).unwrap_or(&pair));
    let _ = window.update(cx, |shell, _, cx| shell.close_lightbox(cx));
    let _ = window.update(cx, |shell, _, cx| shell.open_lightbox(vec!["/x/after-login.png".into(), "/x/other.png".into()], 0, cx));
    key(cx, "escape");
    check("escape closes the screenshot viewer", window.update(cx, |shell, _, _| shell.lightbox.is_none()).unwrap_or(false));

    // Tasks → Screens: Up and Down choose a view's before and after pictures across tasks without
    // marking anything seen, Return opens them compared, and in that viewer Up and Down go on to
    // the next pictures, both sides at once, while Command-Down steps through the changes.
    let base = std::env::temp_dir().join(format!("coop-gui-pairs-{}", std::process::id()));
    let draw_pair = |task: &str, view: &str, shade: u8| -> Vec<model::Shot> {
        let dir = base.join(task).join("screenshots").join(view);
        let _ = std::fs::create_dir_all(&dir);
        let mut picture = image::RgbaImage::from_pixel(320, 200, image::Rgba([shade, shade, 30, 255]));
        let before = dir.join("before.png");
        let _ = picture.save(&before);
        for (x, y) in (100..160).flat_map(|x| (60..90).map(move |y| (x, y))) {
            picture.put_pixel(x, y, image::Rgba([240, 240, 240, 255]));
        }
        let after = dir.join("v1.png");
        let _ = picture.save(&after);
        [before, after].iter().map(|p| p.to_string_lossy().into_owned()).map(|path| model::Shot { key: model::shot_key(&path), path }).collect()
    };
    let first: Vec<model::Shot> = draw_pair("2026-12-14-pairs-a", "rail-scrolled", 40).into_iter().chain(draw_pair("2026-12-14-pairs-a", "rail-top", 60)).collect();
    let second = draw_pair("2026-12-14-pairs-b", "map", 80);
    // Two finished tasks take these pictures; their own come back after the check.
    let kept = window
        .update(cx, |shell, _, _| {
            let mut kept = Vec::new();
            shell.shared().update(|w| {
                let done = w.projects.iter_mut().flat_map(|p| {
                    let name = p.name.clone();
                    p.tasks.iter_mut().filter(|t| t.state == model::TaskState::Done).map(move |t| (name.clone(), t))
                });
                for ((project, t), shots) in done.zip([first.clone(), second.clone()]) {
                    kept.push((project, t.id.clone(), std::mem::replace(&mut t.more.shots, shots)));
                }
            });
            kept
        })
        .unwrap_or_default();
    let _ = window.update(cx, |shell, window, cx| {
        shell.close_task(cx);
        shell.go(Page::Tasks, cx);
        (shell.task_group, shell.screens_show_seen, shell.screens_pick, shell.screens_pair) = (model::TaskGroup::Screens, true, None, None);
        window.blur(cx);
        cx.notify();
    });
    send(cx, vec![]);
    let pairs = |cx: &mut gpui::AsyncApp| {
        window
            .update(cx, |shell, _, _| {
                let steps = shell.steps.borrow();
                steps.iter().filter_map(|(s, ..)| if let crate::ui::ListStep::Pair(p, id, w) = s { Some((p.clone(), id.clone(), w.clone())) } else { None }).collect::<Vec<_>>()
            })
            .unwrap_or_default()
    };
    let chosen = |cx: &mut gpui::AsyncApp| window.update(cx, |shell, _, _| shell.screens_pair.clone()).ok().flatten();
    let order = pairs(cx);
    let ours: Vec<usize> = order.iter().enumerate().filter(|(_, p)| kept.iter().any(|(project, id, _)| p.0 == *project && p.1 == *id)).map(|(i, _)| i).collect();
    if kept.len() == 2 && ours.len() == 3 {
        let seen_before = window.update(cx, |shell, _, _| shell.seen.len()).unwrap_or(0);
        // From nothing chosen, Down takes the first; each Down the next, Up the one before.
        let mut walked = Vec::new();
        for _ in 0..=ours[2] {
            key(cx, "down");
            walked.push(chosen(cx));
        }
        key(cx, "up");
        let back = chosen(cx);
        let stepped = walked.iter().zip(&order).all(|(got, want)| got.as_ref() == Some(want)) && back.as_ref() == order.get(ours[2] - 1);
        let unmarked = window.update(cx, |shell, _, _| shell.seen.len()).unwrap_or(0) == seen_before && window.update(cx, |shell, _, _| shell.lightbox.is_none()).unwrap_or(false);
        let ringed = drawn_box(any, cx, "chosen pair").await.is_some();
        check("Up and Down choose the Screens view's pictures in order across tasks, marking nothing seen", stepped && unmarked && ringed);
        if !(stepped && unmarked && ringed) {
            println!("     walked {walked:?}, back {back:?}, order {order:?}, unmarked {unmarked}, ringed {ringed}");
        }
        // Return opens the chosen pictures compared; Down goes on to the next task's pictures.
        let _ = window.update(cx, |shell, _, cx| {
            shell.screens_pair = Some(order[ours[1]].clone());
            cx.notify();
        });
        send(cx, vec![]);
        key(cx, "enter");
        let shows = |cx: &mut gpui::AsyncApp| {
            window
                .update(cx, |shell, _, _| {
                    let view = shell.lightbox.as_ref()?;
                    let (left, right) = view.pair()?;
                    Some((view.task.clone()?, left, right))
                })
                .ok()
                .flatten()
        };
        let named = |p: &(String, String, String), shots: &[model::Shot]| {
            let of = |end: &str| shots.iter().map(|s| s.path.clone()).find(|path| path.ends_with(&format!("/{}/{end}", p.2)));
            Some((p.1.clone(), of("before.png")?, of("v1.png")?))
        };
        let opened = shows(cx) == named(&order[ours[1]], &first);
        key(cx, "down");
        let crossed = shows(cx) == named(&order[ours[2]], &second) && chosen(cx).as_ref() == Some(&order[ours[2]]);
        draw_until(any, cx, "the next task's pictures are compared", |cx| {
            window.update(cx, |shell, _, _| shell.lightbox.as_ref().and_then(|v| v.diff.as_ref()).is_some_and(|d| d.result.is_some())).unwrap_or(false)
        })
        .await;
        key(cx, "cmd-down");
        let change = window.update(cx, |shell, _, _| shell.lightbox.as_ref().map(|v| (v.change, v.task.clone()))).ok().flatten();
        let changed = change == Some((Some(0), Some(order[ours[2]].1.clone())));
        check("Return opens the chosen pictures compared, Down goes on to the next task's, Command-Down to a change", opened && crossed && changed);
        if !(opened && crossed && changed) {
            println!("     opened {opened}, crossed {crossed}, change {change:?}");
        }
        let _ = window.update(cx, |shell, _, cx| shell.close_lightbox(cx));
    } else {
        check("the simulated world has two finished tasks for the Screens view's pictures", false);
        println!("     tasks {}, views listed {}", kept.len(), ours.len());
    }
    // A task's own pictures: Up and Down in the viewer go to the task's next view and stop at its
    // last, and a comparison stays a comparison.
    if let Some((project, id, _)) = kept.first() {
        let paths: Vec<String> = first.iter().map(|s| s.path.clone()).collect();
        let sets: Vec<Vec<String>> = model::shot_views(&paths).0.iter().map(|v| v.all()).collect();
        let _ = window.update(cx, |shell, _, cx| {
            shell.open_task(project, id, cx);
            shell.open_lightbox(sets[0].clone(), 1, cx);
            shell.lightbox_compare(cx);
        });
        let sides = |cx: &mut gpui::AsyncApp| window.update(cx, |shell, _, _| shell.lightbox.as_ref().and_then(|v| v.pair())).ok().flatten();
        let pair = |set: &[String]| Some((set[0].clone(), set[1].clone()));
        key(cx, "down");
        let next = sides(cx);
        key(cx, "down");
        let held = sides(cx);
        key(cx, "up");
        let back = sides(cx);
        let ok = sets.len() == 2 && next == pair(&sets[1]) && held == pair(&sets[1]) && back == pair(&sets[0]);
        check("Up and Down in a task's own pictures go to its next view, compared, and stop at the last", ok);
        if !ok {
            println!("     sets {sets:?}, next {next:?}, held {held:?}, back {back:?}");
        }
        let _ = window.update(cx, |shell, _, cx| {
            shell.close_lightbox(cx);
            shell.close_task(cx);
        });
    }
    let _ = window.update(cx, |shell, _, cx| {
        shell.shared().update(|w| {
            for (project, id, shots) in &kept {
                if let Some(t) = w.projects.iter_mut().find(|p| p.name == *project).and_then(|p| p.tasks.iter_mut().find(|t| t.id == *id)) {
                    t.more.shots = shots.clone();
                }
            }
        });
        (shell.task_group, shell.screens_show_seen, shell.screens_pair) = (model::TaskGroup::State, false, None);
        cx.notify();
    });
    let _ = std::fs::remove_dir_all(&base);

    // All projects opens the pending network requests in the header.
    // Menu order: ledger, orbit-web, dispatch.
    let _ = window.update(cx, |shell, _, cx| {
        shell.demo.update(demo::multiple_approvals);
        shell.scope = Default::default();
        shell.go(Page::Network, cx);
    });
    send(cx, vec![]);
    press_drawn(cx, "network access").await;
    press_drawn(cx, "pending project orbit-web").await;
    let opened = window.update(cx, |shell, _, _| (shell.approval.clone(), shell.scope.project.clone())).unwrap_or_default();
    check("the Network header opens the selected project's access request", opened == (Some("orbit-web".into()), Some("orbit-web".into())));
    let _ = window.update(cx, |shell, _, cx| {
        shell.close_approval(cx);
        shell.scope = Default::default();
    });
    // Only a review coop marks needs_terminal (a value JSON cannot carry) offers the console;
    // an ordinary review never draws that button.
    let mut console_offered = Vec::new();
    for terminal in [false, true] {
        let _ = window.update(cx, |shell, _, cx| {
            shell.open_approval("orbit-web", cx);
            if terminal {
                let mut doc = shell.approve.as_ref().and_then(|s| s.doc()).unwrap_or_else(|| serde_json::json!({"pending": true}));
                doc["needs_terminal"] = "The path \"/work/caf\\xe9\" is not valid UTF-8, so JSON cannot carry it exactly.".into();
                shell.approve = Some(crate::approve::Session::simulated("orbit-web", Some(doc)));
            }
        });
        cx.background_executor().timer(Duration::from_millis(200)).await;
        let _ = crate::controls::take_place("approval console");
        for _ in 0..3 {
            let _ = cx.update_window(any, |_, window, cx| window.draw(cx).clear(cx));
        }
        console_offered.push(crate::controls::take_place("approval console").is_some());
        let _ = window.update(cx, |shell, _, cx| {
            shell.close_approval(cx);
            shell.scope = Default::default();
        });
    }
    check("only a review JSON cannot carry offers the console; any other is answered in the panel", console_offered == [false, true]);
    // Beside a session's panel the button stays, and the settings open in that panel's place.
    let _ = window.update(cx, |shell, _, cx| shell.open_record("atlas-api", "c2d8", cx));
    let beside = press_drawn(cx, "network access").await && press_drawn(cx, "pending project orbit-web").await;
    let replaced = window.update(cx, |shell, _, _| shell.record.is_none() && shell.approval.as_deref() == Some("orbit-web")).unwrap_or(false);
    check("the Network settings button stays beside a session's panel and opens in its place", beside && replaced);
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
    press_drawn(cx, "network access").await;
    press_drawn(cx, "pending project atlas-api").await;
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
    // Build review may cover an existing network question. No shortcut
    // may answer the one underneath, and Escape returns to that question.
    let _ = window.update(cx, |s, _, cx| s.review_box("ledger", "/demo", false, cx));
    cx.background_executor().timer(Duration::from_millis(200)).await;
    let old = window.update(cx, |s, _, _| {
        s.rest();
        s.request_stamp()
    }).unwrap_or_default();
    key(cx, "cmd-enter");
    cx.background_executor().timer(Duration::from_millis(200)).await;
    let open = window.update(cx, |s, _, cx| {
        let loaded = s.build_review.as_ref().and_then(|r| r.files.as_ref()).is_some_and(|f| f.changes.len()==2);
        s.refresh_box_review(true, cx);
        loaded && old != s.request_stamp()
    }).unwrap_or(false);
    check("a fresh build review resets keyboard consent and leaves the access request alone", open && waiting(cx));
    key(cx, "escape");
    cx.background_executor().timer(Duration::from_millis(200)).await;
    let back = window.update(cx, |s, _, _| s.build_review.is_none() && s.approval.as_deref()==Some("ledger")).unwrap_or(false);
    check("Escape cancels just the build review", back && waiting(cx));
    // Approve is a button that grants. The app never leaves the keyboard on it, and Return
    // presses it only after a person's own Tab put the keyboard there and it rested there.
    send(cx, vec![]);
    let on_guarded = |cx: &mut gpui::AsyncApp| window.update(cx, |_, window, cx| window.focused(cx).is_some_and(|at| crate::controls::guarded(&at))).unwrap_or(true);
    let approve = window.update(cx, |_, _, _| crate::controls::guarded_all().into_iter().next()).ok().flatten();
    check("an open request's Approve is guarded and opens without the keyboard", approve.is_some() && !on_guarded(cx));
    if let Some(approve) = approve {
        // The app itself moving the keyboard there, while the keyboard is in use: taken off again.
        let _ = window.update(cx, |_, window, cx| {
            crate::controls::set_keys(true, cx);
            window.focus(&approve, cx);
        });
        send(cx, vec![]);
        send(cx, vec![]);
        check("the keyboard the app put on Approve is taken off it", !on_guarded(cx));
        // A mouse press that left focus there: no key presses the button, however long it rests.
        let _ = window.update(cx, |_, window, cx| {
            crate::controls::set_keys(false, cx);
            window.focus(&approve, cx);
        });
        send(cx, vec![]);
        let _ = window.update(cx, |s, _, _| s.rest());
        key(cx, "enter");
        cx.background_executor().timer(Duration::from_millis(300)).await;
        check("Return on an Approve the mouse left focus on approves nothing", waiting(cx));
        // A person's Tab reaches it; Return at once, and a held Return after a rest, approve nothing.
        // From the panel itself, so the page under it is not scrolled.
        let _ = window.update(cx, |s, window, cx| window.focus(&s.panel_handle(crate::panels::Panel::Detail).clone(), cx));
        send(cx, vec![]);
        let mut reached = false;
        for _ in 0..30 {
            key(cx, "tab");
            if window.update(cx, |_, window, _| approve.is_focused(window)).unwrap_or(false) {
                reached = true;
                break;
            }
        }
        check("Tab reaches Approve", reached);
        key(cx, "enter");
        cx.background_executor().timer(Duration::from_millis(300)).await;
        check("Return just after Tab reached Approve approves nothing", waiting(cx) && reached);
        let _ = window.update(cx, |s, _, _| s.rest());
        if let Ok(enter) = Keystroke::parse("enter") {
            send(cx, vec![PlatformInput::KeyDown(KeyDownEvent { keystroke: enter.clone(), is_held: false, prefer_character_input: false })]);
            send(cx, vec![PlatformInput::KeyDown(KeyDownEvent { keystroke: enter.clone(), is_held: true, prefer_character_input: false })]);
            send(cx, vec![PlatformInput::KeyUp(gpui::KeyUpEvent { keystroke: enter })]);
        }
        cx.background_executor().timer(Duration::from_millis(300)).await;
        check("a held Return on Approve approves nothing", waiting(cx));
        // A held Tab stops short of the button, and Shift-Tab from the first control does not wrap to it.
        key(cx, "shift-tab");
        let before = window.update(cx, |_, window, cx| window.focused(cx)).ok().flatten();
        key(cx, "shift-tab");
        if let Ok(tab) = Keystroke::parse("tab") {
            // The first key-down is the press; the second, with no key-up between, its repeat.
            send(cx, vec![PlatformInput::KeyDown(KeyDownEvent { keystroke: tab.clone(), is_held: false, prefer_character_input: false })]);
            send(cx, vec![PlatformInput::KeyDown(KeyDownEvent { keystroke: tab.clone(), is_held: true, prefer_character_input: false })]);
            send(cx, vec![PlatformInput::KeyUp(gpui::KeyUpEvent { keystroke: tab })]);
        }
        let stayed = window.update(cx, |_, window, cx| window.focused(cx)).ok().flatten() == before;
        check("a held Tab stops short of Approve", stayed && !on_guarded(cx));
        let _ = window.update(cx, |s, window, cx| {
            window.blur(cx);
            s.rest();
        });
        send(cx, vec![]);
    }
    // A key press in another field never approves: with the cursor in the activity search, which
    // keeps the request open behind it, Cmd-Return leaves the request waiting.
    let _ = window.update(cx, |shell, window, cx| {
        shell.open_activity(false, true, cx);
        window.focus(&gpui::Focusable::focus_handle(shell.activity.search.read(cx), cx), cx);
    });
    send(cx, vec![]);
    key(cx, "cmd-enter");
    cx.background_executor().timer(Duration::from_millis(300)).await;
    check("cmd-return in the Network page's search leaves the request waiting", waiting(cx));
    let _ = window.update(cx, |shell, window, cx| {
        shell.activity.open = false;
        window.blur(cx);
    });
    // Within a second of a field having the keyboard the press was meant as "send": nothing.
    key(cx, "cmd-enter");
    cx.background_executor().timer(Duration::from_millis(300)).await;
    check("cmd-return just after a field had the keyboard approves nothing", waiting(cx));
    let _ = window.update(cx, |s, _, _| s.rest());
    // Cmd-Return approves the open request, as its Approve button does, while no field has the keyboard.
    key(cx, "cmd-enter");
    cx.background_executor().timer(Duration::from_millis(300)).await;
    check("approving in the panel with cmd-return settles the request", !waiting(cx));
    let shown = window
        .update(cx, |shell, _, _| {
            let world = shell.shared().world.lock().unwrap_or_else(|e| e.into_inner());
            crate::views::network::has_side_panel(shell, &world) && shell.approve.as_ref().is_some_and(|s| s.done() == Some(true))
        })
        .unwrap_or(false);
    check("an approval's result stays in the panel until it is closed", shown);
    let _ = window.update(cx, |shell, _, cx| {
        shell.close_approval(cx);
        shell.scope = Default::default();
    });
    // An Approve in the panel takes the project's row out of Needs you, and the count drops. The
    // check makes ledger's request wait again itself, so it holds wherever it runs.
    let ledger_waits = |cx: &mut gpui::AsyncApp| {
        window
            .update(cx, |shell, _, _| {
                let world = shell.shared().world.lock().unwrap_or_else(|e| e.into_inner());
                let all = model::Scope::default();
                let needs = crate::views::needs::in_order(&world, &all);
                let row = needs.iter().any(|n| n.kind == model::NeedKind::Approval && n.project == "ledger");
                (row, crate::views::needs::row_count(&needs))
            })
            .unwrap_or_default()
    };
    let _ = window.update(cx, |shell, _, _| shell.demo.update(|w| demo::unapproved(w, "ledger")));
    let staged = ledger_waits(cx);
    let _ = window.update(cx, |shell, _, cx| shell.open_approval("ledger", cx));
    cx.background_executor().timer(Duration::from_millis(200)).await;
    let _ = window.update(cx, |shell, _, cx| shell.answer_approval(true, cx));
    cx.background_executor().timer(Duration::from_millis(300)).await;
    let answered = ledger_waits(cx);
    check(
        "a simulated Approve takes the project's row out of Needs you and lowers the count",
        staged.0 && !answered.0 && answered.1 < staged.1,
    );
    let _ = window.update(cx, |shell, _, cx| {
        shell.close_approval(cx);
        shell.scope = Default::default();
    });

    // Files a box proposes to change on this computer: their own row in Needs you, their own
    // section in the panel and their own two buttons, answered by the files' digest alone.
    let files_wait = |cx: &mut gpui::AsyncApp| {
        window
            .update(cx, |shell, _, _| {
                let world = shell.shared().world.lock().unwrap_or_else(|e| e.into_inner());
                world.needs.iter().any(|n| n.kind == model::NeedKind::Approval && n.project == "ledger" && n.title == model::HOST_FILES_WAIT)
            })
            .unwrap_or(false)
    };
    let files_shown = |cx: &mut gpui::AsyncApp| {
        window
            .update(cx, |shell, _, _| shell.approve.as_ref().map(|s| s.review()).and_then(|r| r.host_files.map(|f| (r.question.is_none(), f.changes.len(), f.applicable, f.after))))
            .ok()
            .flatten()
            .unwrap_or_default()
    };
    let files_args = |cx: &mut gpui::AsyncApp| window.update(cx, |shell, _, _| shell.approve.as_ref().map(|s| s.host_files_args()).unwrap_or_default()).unwrap_or_default();
    let digest = demo::host_files_json()["digest"].as_str().unwrap_or_default().to_string();
    for (button, word, said) in [("host-files-no", "--no", "Files not applied."), ("host-files-yes", "--yes", "Files applied: 2")] {
        let _ = window.update(cx, |shell, _, cx| {
            shell.demo.update(|w| demo::host_files(w, "ledger"));
            shell.open_approval("ledger", cx);
        });
        cx.background_executor().timer(Duration::from_millis(200)).await;
        let (row, opened) = (files_wait(cx), files_shown(cx));
        check(&format!("proposed files wait in Needs you and open alone in the panel ({word})"), row && (opened.0, opened.1, opened.2) == (true, 3, 2));
        // The buttons sit under every change: scrolled to, then pressed where they are drawn.
        let _ = cx.update_window(any, |_, window, cx| window.draw(cx).clear(cx));
        let _ = window.update(cx, |shell, _, cx| {
            let body = shell.scroll("approval-body").handle.clone();
            body.set_offset(point(px(0.), -body.max_offset().y));
            cx.notify();
        });
        let pressed = press_drawn(cx, button).await;
        cx.background_executor().timer(Duration::from_millis(300)).await;
        let (after, args) = (files_shown(cx), files_args(cx));
        check(
            &format!("the files' own button answers with the files' digest and nothing else ({word})"),
            pressed && args == ["approve", "--host-files-digest", digest.as_str(), word] && after.3 == [said] && after.1 == 0 && !files_wait(cx),
        );
        let _ = window.update(cx, |shell, _, cx| shell.close_approval(cx));
    }

    // A personal file uses the same buttons, independently of network approval.
    for (kind, path) in [("rules", "rules/review.rules"), ("commands", "commands/review.md"), ("hooks", "hooks/review.sh"), ("plugins", "home/plugins"), ("settings", "home/config.toml")] {
        let _ = window.update(cx, |shell, _, cx| {
            shell.open_approval("ledger", cx);
            let doc = serde_json::json!({
                "version":2, "project":"/ledger", "pending":false,
                "host_files":{"personal_kind":kind, "digest":digest, "changes":[{
                    "path_display":path, "path":path, "operation":"create", "mode":"0600",
                    "origin": if matches!(kind, "commands" | "hooks" | "plugins") { "claude account work" } else { "codex account work" },
                    "location": match kind { "plugins" => "/Users/sam/.config/coop/agents/claude/native-homes/work/ledger/home/plugins", "settings" => "/Users/sam/.config/coop/agents/codex/native-homes/work/ledger/home/config.toml", _ => "" },
                    "diff": if kind=="plugins" { serde_json::json!([{"kind":"note","text":"32 files in this folder"}]) } else if kind=="hooks" { serde_json::json!([{"kind":"add","text":"git diff --check"}]) } else if kind=="settings" { serde_json::json!([{"kind":"note","text":"MCP servers added"}, {"kind":"note","text":"Notification command added"}]) } else { serde_json::json!([{"kind":"add", "text":"# Review project changes"}]) }
                }]}
            });
            shell.approve = Some(crate::approve::Session::simulated("ledger", Some(doc)));
            cx.notify();
        });
        send(cx, vec![]);
        let opened = files_shown(cx);
        check(&format!("personal {kind} open separately for review"), (opened.0, opened.1, opened.2) == (true, 1, 1));
        snap(cx, &format!("personal-{kind}"));
        let _ = window.update(cx, |shell, _, cx| shell.close_approval(cx));
    }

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
    // A service with no known port gets a port field. While it has the keyboard, Cmd-Return
    // approves nothing; Add this rule adds only its rule, and the review is read again.
    send(cx, vec![]);
    let _ = window.update(cx, |shell, window, cx| {
        let field = shell.service_port("worker", cx);
        field.update(cx, |f, cx| f.set_text("8080", cx));
        window.focus(&gpui::Focusable::focus_handle(field.read(cx), cx), cx);
    });
    send(cx, vec![]);
    key(cx, "cmd-enter");
    cx.background_executor().timer(Duration::from_millis(300)).await;
    let waits = window.update(cx, |s, _, _| s.approve.as_ref().is_some_and(|a| a.done().is_none())).unwrap_or(false);
    check("cmd-return in a service's port field approves nothing", waits);
    let _ = window.update(cx, |_, window, cx| window.blur(cx));
    send(cx, vec![]);
    let at = window.update(cx, |s, _, _| s.scroll("service-add-worker").handle.bounds()).ok().filter(|b| b.size.width > px(0.));
    if let Some(b) = at {
        click(cx, f32::from(b.center().x), f32::from(b.center().y));
    }
    cx.background_executor().timer(Duration::from_millis(300)).await;
    let added = window
        .update(cx, |s, _, _| s.service_adding.is_none() && s.service_refused.is_none() && s.approve.as_ref().is_some_and(|a| a.done().is_none()))
        .unwrap_or(false);
    check("Add this rule on a service's port reads the review again and approves nothing", at.is_some() && added);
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

    // Tracked files their names hide: a file shown to boxes that changed waits in Needs you, and each
    // row's own button answers for that file and the content listed, in the panel.
    let _ = window.update(cx, |shell, _, cx| {
        shell.close_approval(cx);
        shell.demo.update(|w| demo::hidden_file_changed(w, "orbit-web"));
        shell.open_approval("orbit-web", cx);
    });
    cx.background_executor().timer(Duration::from_millis(200)).await;
    let hidden = |cx: &mut gpui::AsyncApp| {
        window
            .update(cx, |shell, _, _| shell.approve.as_ref().map(|s| (s.review().hidden_files.files.iter().map(|f| (f.shown, f.changed)).collect::<Vec<_>>(), s.hidden_file_args())))
            .ok()
            .flatten()
            .unwrap_or_default()
    };
    let digests: Vec<String> = demo::hidden_files_json(true).as_array().into_iter().flatten().map(|f| f["digest"].as_str().unwrap_or_default().to_string()).collect();
    let before = hidden(cx).0;
    let (at, shown) = ((false, true), (true, false));
    let own = window
        .update(cx, |shell, _, _| {
            let world = shell.shared().world.lock().unwrap_or_else(|e| e.into_inner());
            let network = world.project("orbit-web").is_some_and(|p| p.waits_on_network());
            shell.page == Page::Loadout && shell.approval_hidden && !network && crate::views::loadout::waiting(&world, Some("orbit-web")) > 0
        })
        .unwrap_or(false);
    check("a shown file that changed is hidden again and waits", before == [at, (false, false), (false, false), (false, false), (false, false)] && unapproved(cx));
    check("changed hidden files wait on the Loadout page, not among the network requests", own);
    snap(cx, "hidden-files-changed");
    // One press shows a certificate. A private key takes two, and only its answer names it a secret.
    for (key, flag, path, digest, rows, waits) in [
        ("hidden-show certs/public.pem", "--share-file", "certs/public.pem", 1, [at, shown, (false, false), (false, false)], true),
        ("hidden-show certs/partner-ca.pem", "--share-file", "certs/partner-ca.pem", 0, [shown, shown, (false, false), (false, false)], false),
        ("hidden-hide certs/public.pem", "--unshare-file", "certs/public.pem", 1, [shown, (false, false), (false, false), (false, false)], false),
        ("hidden-show test/fixtures/server.key", "--share-file", "test/fixtures/server.key", 3, [shown, (false, false), (false, false), shown], false),
    ] {
        let secret = path.ends_with(".key");
        let was = hidden(cx);
        let mut pressed = press_drawn(cx, key).await;
        if secret {
            cx.background_executor().timer(Duration::from_millis(300)).await;
            check("the first press on a private key shows nothing", hidden(cx) == was);
            snap(cx, "hidden-files-armed");
            pressed &= press_drawn(cx, key).await;
        }
        cx.background_executor().timer(Duration::from_millis(300)).await;
        let (after, args) = hidden(cx);
        let mut wanted = vec!["approve", flag, path, "--digest", &digests[digest], "--yes"];
        wanted.extend(secret.then_some("--secret"));
        check(
            &format!("{key} answers for that file and its content alone"),
            pressed && after[..4] == rows && after[4] == (false, false) && args == wanted && unapproved(cx) == waits,
        );
    }
    snap(cx, "hidden-files-answered");
    // A Git LFS file that boxes get as a pointer is released by its own hash and digest, on the second
    // press. The others stay, and a project with none shows no section.
    let lfs = |cx: &mut gpui::AsyncApp| window.update(cx, |shell, _, _| shell.approve.as_ref().map(|s| s.review().lfs)).ok().flatten().unwrap_or_default();
    let entry = demo::lfs_json("orbit-web")["withheld"][0].clone();
    let (hash, digest) = (entry["sha256"].as_str().unwrap_or_default(), entry["digest"].as_str().unwrap_or_default());
    let release = format!("lfs-release {hash}");
    let first = lfs(cx).files.len() == 2 && press_drawn(cx, &release).await && lfs(cx).files.len() == 2 && lfs(cx).args.is_empty();
    cx.background_executor().timer(Duration::from_millis(300)).await;
    snap(cx, "lfs-armed");
    let second = press_drawn(cx, &release).await;
    cx.background_executor().timer(Duration::from_millis(300)).await;
    let after = lfs(cx);
    check(
        "Release takes two presses, and gives boxes that Git LFS file alone",
        first && second && after.files.len() == 1 && after.files[0].hash != hash && after.args == ["lfs", "release", hash, "--digest", digest, "--yes"],
    );
    // A row that can be released shows every path, however many there are.
    let paths: Vec<String> = (1..=9).map(|i| format!("assets/many/{i}.psd")).collect();
    let _ = window.update(cx, |shell, _, cx| {
        if let Some(session) = &shell.approve {
            session.simulate_lfs(&serde_json::json!({"withheld": [{"sha256": "aa", "digest": "d", "paths": paths, "paths_display": paths}]}));
        }
        cx.notify();
    });
    let all = drawn_box(window.into(), cx, "lfs-release aa").await.is_some() && drawn_box(window.into(), cx, "lfs-path assets/many/9.psd").await.is_some();
    check("a Git LFS file that can be released shows all of its paths", all);
    let _ = window.update(cx, |shell, _, cx| {
        if let Some(session) = &shell.approve {
            session.simulate_lfs(&demo::lfs_json("ledger"));
        }
        cx.notify();
    });
    let left = format!("lfs-release {}", after.files.first().map(|f| f.hash.as_str()).unwrap_or_default());
    check("a project with no withheld Git LFS file shows none", lfs(cx).is_empty() && drawn_box(window.into(), cx, &left).await.is_none());
    // A damaged record of the approvals is reset in the panel, on the second press. Another failure
    // offers no reset.
    let other = window
        .update(cx, |shell, _, cx| {
            let doc = serde_json::json!({"version": 2, "pending": false, "hidden_files_error": "Git failed"});
            shell.approve = Some(crate::approve::Session::simulated("orbit-web", Some(doc)));
            cx.notify();
        })
        .is_ok()
        && drawn_box(window.into(), cx, "hidden-reset").await.is_none();
    let _ = window.update(cx, |shell, _, cx| {
        shell.approve = Some(crate::approve::Session::simulated("orbit-web", Some(demo::hidden_files_damaged_json())));
        cx.notify();
    });
    let damaged = |cx: &mut gpui::AsyncApp| {
        window.update(cx, |shell, _, _| shell.approve.as_ref().map(|s| s.review().hidden_files)).ok().flatten().unwrap_or_default()
    };
    let first = press_drawn(cx, "hidden-reset").await && damaged(cx).damaged && hidden(cx).1.is_empty();
    cx.background_executor().timer(Duration::from_millis(300)).await;
    let second = press_drawn(cx, "hidden-reset").await;
    cx.background_executor().timer(Duration::from_millis(300)).await;
    let (rows, args) = hidden(cx);
    check("only a damaged record of hidden files offers Reset", other);
    check(
        "Reset takes two presses, and every file is hidden after it",
        first && second && !damaged(cx).damaged && rows == [(false, false); 5] && args == ["approve", "--reset-hidden-files", "--yes"],
    );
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
    // The question after a yes is answered only by its button: a quick second Cmd-Return says nothing.
    key(cx, "cmd-enter");
    cx.background_executor().timer(Duration::from_millis(300)).await;
    let kept = window.update(cx, |shell, _, _| shell.approve.as_ref().map(|s| (s.review().question, s.done()))).ok().flatten();
    check("cmd-return never answers the question that follows a yes", kept == Some((Some("Trust these host keys?".into()), None)));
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
    // A file let go over the panel's foot is named in the message; over the task above it, it is
    // offered to the task's pictures, which take only pictures.
    let _ = window.update(cx, |shell, _, cx| {
        shell.go(Page::Tasks, cx);
        shell.message_files.clear();
        shell.toast = None;
    });
    draw(cx);
    let drop_at = |cx: &mut gpui::AsyncApp, y: f32| {
        let position = point(px(1190.), px(y));
        let paths = gpui::ExternalPaths(vec![std::env::current_exe().unwrap_or_default()].into());
        // A key is pressed first, as when the person types the message, and the file comes in
        // with no pointer move between: GPUI counts a file event as no pointer input, so the
        // window must count it as one. The file is held over the panel for a frame and let go.
        key(cx, "f19");
        send(cx, vec![PlatformInput::FileDrop(gpui::FileDropEvent::Entered { position, paths })]);
        send(cx, vec![PlatformInput::FileDrop(gpui::FileDropEvent::Submit { position })]);
    };
    let foot = window.update(cx, |shell, _, _| shell.composer_top.get()).unwrap_or(f32::MAX);
    drop_at(cx, foot + 4.);
    let named = window.update(cx, |shell, _, _| shell.message_files.len() == 1 && shell.toast.is_none()).unwrap_or(false);
    drop_at(cx, foot - 40.);
    let offered = window
        .update(cx, |shell, _, _| shell.message_files.len() == 1 && shell.toast.as_ref().is_some_and(|t| t.text.contains("Drop pictures here")))
        .unwrap_or(false);
    check("a file dropped on the task panel's foot goes in the message, and above it to the task", foot < 900. && named && offered);
    let _ = window.update(cx, |shell, _, cx| {
        shell.message_files.clear();
        shell.thread_input.update(cx, |i, cx| i.set_text("", cx));
        shell.toast = None;
        shell.put_label("billing".into(), cx);
        shell.remove_label("billing", cx);
        shell.close_task(cx);
    });
    let kept = window.update(cx, |shell, _, cx| shell.doc_reader_texts(cx).len()).unwrap_or(1);
    check("closing the task drops the fields that held its text", kept == 0);
    check("a label taken off a task is gone", !labels_of(cx, "Lock a closed").contains(&"billing".to_string()));
    key(cx, "ctrl-1");
    press_drawn(cx, "rail project atlas-api").await;
    check("a click on a project narrows to it", scope(cx).project.as_deref() == Some("atlas-api") && scope(cx).run.is_none());
    press_drawn(cx, "rail agent a41c").await;
    check("a click on an agent under it narrows to that agent", scope(cx).run.as_deref() == Some("a41c"));
    press_drawn(cx, "rail all projects").await;
    check("All projects clears the scope", scope(cx).is_all());
    // A long list scrolls under All projects, which stays where it was, above the list's area.
    let listed = window.update(cx, |shell, _, _| {
        let mut first = 0;
        shell.shared().update(|w| {
            first = w.projects.len();
            for i in first..first * 8 {
                let mut p = w.projects[i % first].clone();
                (p.name, p.path) = (format!("{}-{i}", p.name), format!("{}-{i}", p.path));
                w.projects.push(p);
            }
        });
        first
    });
    let all_before = drawn_box(any, cx, "rail all projects").await;
    let list = window.update(cx, |s, _, _| s.scroll("projects").handle).unwrap_or_default();
    send(
        cx,
        vec![PlatformInput::Scroll(gpui::ScrollEvent {
            position: list.bounds().center(),
            delta: gpui::ScrollDelta::Pixels(point(px(0.), px(-300.))),
            modifiers: Modifiers::default(),
            touch_phase: gpui::TouchPhase::Moved,
            source: Default::default(),
        })],
    );
    send(cx, Vec::new());
    let all_after = drawn_box(any, cx, "rail all projects").await;
    check(
        "the project list scrolls under All projects, which stays in place above it with a gap",
        list.offset().y < px(0.) && all_before.is_some() && all_after == all_before && all_before.is_some_and(|b| list.bounds().top() - b.bottom() >= px(4.)),
    );
    list.set_offset(point(px(0.), px(0.)));
    let _ = window.update(cx, |shell, _, _| shell.shared().update(|w| w.projects.truncate(listed.unwrap_or(usize::MAX))));
    // While the sample project is visited, its way back is a small button at the rail's left edge,
    // as wide as its label: not a bar across the rail.
    let _ = window.update(cx, |s, _, cx| {
        s.visiting_demo = true;
        cx.notify();
    });
    let leave = drawn_box(any, cx, "leave demo").await;
    let _ = window.update(cx, |s, _, cx| {
        s.visiting_demo = false;
        cx.notify();
    });
    let rail = list.bounds();
    if !leave.is_some_and(|b| b.size.width < rail.size.width * 0.75 && b.left() - rail.left() < px(16.) && b.size.height < px(25.)) {
        println!("      leave {leave:?}, project list {rail:?}");
    }
    check(
        "Leave the demo is a small button at the rail's left, narrower than the rail",
        leave.is_some_and(|b| b.size.width < rail.size.width * 0.75 && b.left() - rail.left() < px(16.) && b.size.height < px(25.)),
    );
    press_drawn(cx, "rail Tasks").await;
    check("a click on Tasks in the rail opens the Tasks page", state(cx).0 == Page::Tasks);
    snap(cx, "task-card");
    press_drawn(cx, "task card Lock a closed period against edits").await;
    check("a click on a task card opens its detail", state(cx).1);
    // Opening a task whose column the panel would hide scrolls the board to it, and the board
    // keeps its top: the column headers do not move when the panel opens.
    let board_top = |cx: &mut gpui::AsyncApp| window.update(cx, |s, _, _| s.scroll("board").handle.bounds().top()).ok();
    let top_open = board_top(cx);
    let _ = window.update(cx, |s, _, cx| s.open_task_titled("Store API keys hashed", cx));
    for _ in 0..4 {
        draw(cx);
    }
    let revealed = window
        .update(cx, |s, _, _| {
            let board = s.scroll("board").handle;
            let view = board.bounds();
            // A column's bounds are where it lies before the board's scroll is applied.
            let x = board.offset().x;
            board.bounds_for_item(2).is_some_and(|col| col.left() + x >= view.left() - px(1.) && col.right() + x <= view.right() + px(1.))
        })
        .unwrap_or(false);
    check("opening a task scrolls the board to its column", revealed);
    let _ = window.update(cx, |s, _, cx| s.close_task(cx));
    draw(cx);
    // By label the board scrolls sideways. An up-and-down wheel over a long column moves that
    // column only, and a sideways one moves the board only: GPUI read the first as sideways for
    // the board too, so both moved.
    let _ = window.update(cx, |s, _, cx| {
        s.task_group = model::TaskGroup::Label;
        s.scroll("board").handle.set_offset(point(px(0.), px(0.)));
        cx.notify();
    });
    for _ in 0..4 {
        draw(cx);
    }
    let long_column = window
        .update(cx, |s, _, _| {
            // The demo derives labels from titles. The long column can also be No label.
            (0..12).map(|i| format!("column-l{i}")).chain(["column-l-none".to_string()]).find(|key| {
                let h = s.scroll(key).handle;
                h.max_offset().y > px(40.) && h.bounds().size.width > px(0.) && s.scroll("board").handle.bounds().contains(&h.bounds().center())
            })
        })
        .ok()
        .flatten();
    let places = |cx: &mut gpui::AsyncApp| {
        let key = long_column.clone().unwrap_or_default();
        window.update(cx, |s, _, _| (s.scroll(&key).handle.offset(), s.scroll("board").handle.offset())).unwrap_or_default()
    };
    let turn = |cx: &mut gpui::AsyncApp, by: (f32, f32)| {
        let key = long_column.clone().unwrap_or_default();
        let position = window.update(cx, |s, _, _| s.scroll(&key).handle.bounds().center()).unwrap_or_default();
        send(
            cx,
            vec![PlatformInput::Scroll(gpui::ScrollEvent {
                position,
                delta: gpui::ScrollDelta::Pixels(point(px(by.0), px(by.1))),
                modifiers: Modifiers::default(),
                touch_phase: gpui::TouchPhase::Moved,
                source: Default::default(),
            })],
        );
        draw(cx);
    };
    // Each turn after a pause, so it is a gesture of its own.
    cx.background_executor().timer(Duration::from_millis(450)).await;
    let (column_was, board_was) = places(cx);
    turn(cx, (0., -120.));
    let (column_down, board_down) = places(cx);
    cx.background_executor().timer(Duration::from_millis(450)).await;
    turn(cx, (-120., 0.));
    let (column_side, board_side) = places(cx);
    if long_column.is_none() || column_down.y >= column_was.y || board_down != board_was || column_side != column_down || board_side.x >= board_down.x {
        println!("      column {long_column:?} {column_was:?} -> {column_down:?} -> {column_side:?}, board {board_was:?} -> {board_down:?} -> {board_side:?}");
    }
    check(
        "a wheel over a column moves that column only, and a sideways one the board only",
        long_column.is_some() && column_down.y < column_was.y && board_down == board_was && column_side == column_down && board_side.x < board_down.x,
    );
    let _ = window.update(cx, |s, _, cx| {
        s.task_group = model::TaskGroup::State;
        s.scroll("board").handle.set_offset(point(px(0.), px(0.)));
        cx.notify();
    });
    draw(cx);
    check("the board starts at one height with a task's panel open or closed", top_open.is_some() && board_top(cx) == top_open);
    let atlas = window.update(cx, |s, _, cx| {
        let kept = s.shared().world.lock().unwrap_or_else(|e| e.into_inner()).projects.iter().find(|p| p.name == "atlas-api").cloned();
        s.shared().update(|w| {
            if let Some(p) = w.projects.iter_mut().find(|p| p.name == "atlas-api") {
                p.tasks.iter_mut().for_each(|t| t.more.labels.clear());
            }
        });
        s.set_scope(Some("atlas-api".into()), None, cx);
        kept
    }).ok().flatten();
    for _ in 0..4 {
        draw(cx);
    }
    check("Release fits after Backlog without a label row", atlas.as_ref().is_some_and(|p| !p.releases.is_empty()) && board_top(cx) < top_open);
    if let Some(atlas) = atlas {
        let _ = window.update(cx, |s, _, cx| {
            s.task_group = model::TaskGroup::Forks;
            s.clear_picked(cx);
            cx.notify();
        });
        draw(cx);
        let press = press_drawn(cx, "new fork").await;
        let naming = window.update(cx, |s, _, cx| {
            let open = s.run_menu == Some("plan-name") && s.fork_plans.is_empty();
            s.menu_filter.update(cx, |i, cx| i.set_text("quota", cx));
            open
        }).unwrap_or_default();
        key(cx, "enter");
        let duplicate = window.update(cx, |s, _, cx| {
            let stayed = s.run_menu == Some("plan-name") && s.fork_plans.is_empty();
            s.menu_filter.update(cx, |i, cx| i.set_text("upload-fixes", cx));
            stayed
        }).unwrap_or_default();
        key(cx, "enter");
        let created = window.update(cx, |s, _, _| {
            s.run_menu.is_none() && s.fork_plans.first().is_some_and(|a| a.name == "upload-fixes" && a.ids.is_empty())
        }).unwrap_or_default();
        check("New fork asks for a unique name before adding a lane with Return", press && naming && duplicate && created);

        let rename = press_drawn(cx, "fork actions 1").await && press_drawn(cx, "rename fork").await;
        let _ = window.update(cx, |s, _, cx| s.menu_filter.update(cx, |i, cx| i.set_text("uploads", cx)));
        key(cx, "enter");
        let renamed = window.update(cx, |s, _, _| s.fork_plans.len() == 1 && s.fork_plans[0].name == "uploads").unwrap_or_default();
        check("Rename edits a planned fork in place", rename && renamed);
        let drag = async |cx: &mut gpui::AsyncApp, title: &str, destination: &str| {
            let Some(from) = drawn_at(any, cx, &format!("task card {title}")).await else { return false };
            let Some(to) = drawn_at(any, cx, destination).await else { return false };
            let (button, modifiers) = (MouseButton::Left, Modifiers::default());
            send(cx, vec![
                PlatformInput::MouseMove(MouseMoveEvent { position: from, pressed_button: None, modifiers }),
                PlatformInput::MouseDown(MouseDownEvent { button, position: from, modifiers, click_count: 1, first_mouse: false }),
            ]);
            for position in [point(from.x + px(12.), from.y), to] {
                send(cx, vec![PlatformInput::MouseMove(MouseMoveEvent { position, pressed_button: Some(button), modifiers })]);
            }
            send(cx, vec![PlatformInput::MouseUp(MouseUpEvent { button, position: to, modifiers, click_count: 1 })]);
            draw(cx);
            true
        };
        let mut available = atlas.tasks.iter().filter(|t| t.state == model::TaskState::Todo && t.worker.is_none() && t.fork.is_none());
        let (task, second) = (available.next().unwrap(), available.next().unwrap());
        let empty = drag(cx, &task.title, "task column 1").await;
        let occupied = drag(cx, &second.title, &format!("task card {}", task.title)).await;
        let staged = |cx: &mut gpui::AsyncApp, count| window.update(cx, |s, _, _| {
            s.task.is_none() && s.fork_plans.len() == 1 && s.fork_plans[0].ids.len() == count
        }).unwrap_or_default();
        check("Todo drops reach empty lanes and occupied cards", empty && occupied && staged(cx, 2));
        let returned = drag(cx, &second.title, "task column 0").await;
        check("dragging back to Unassigned removes just that task", returned && staged(cx, 1));
        let reviewed = drag(cx, &second.title, "task column 2").await;
        let offered = window.update(cx, |s, _, _| s.run_menu == Some("plan-name")).unwrap_or_default();
        key(cx, "escape");
        let cancelled = window.update(cx, |s, _, _| s.run_menu.is_none()).unwrap_or_default();
        check("a drop on review offers a new fork and Escape leaves the plan alone", reviewed && offered && cancelled && staged(cx, 1));

        let planned = window.update(cx, |s, window, cx| {
            let saved = s.drafts_text(cx);
            s.fork_plans.clear();
            s.read_drafts(&saved);
            let Some(first) = s.fork_plans.first().cloned() else { return false };
            s.plan_tasks(&atlas.name, None, Some(&task.id), window, cx);
            s.save_fork_name(cx);
            let moved = first.ids.len() == 1 && s.fork_plans.len() == 2 && s.fork_plans[0].ids.is_empty() && s.fork_plans[1].ids == first.ids;
            s.plan_tasks(&atlas.name, Some(""), Some(&task.id), window, cx);
            let returned = s.fork_plans.iter().all(|plan| plan.ids.is_empty());
            s.plan_tasks(&atlas.name, Some(&first.name), Some(&task.id), window, cx);
            let started = s.run_group(&atlas.name, &first, None, cx);
            let world = s.shared().world.lock().unwrap_or_else(|e| e.into_inner());
            let running = world.project(&atlas.name).and_then(|p| p.find_task(&task.id)).is_some_and(|t| t.state == model::TaskState::InProgress);
            moved && returned && started && running && !s.fork_plans.iter().any(|p| p.name == first.name)
        }).unwrap_or_default();
        draw(cx);
        check("a Todo card moves between saved fork plans and runs only after Start", planned);
        let _ = window.update(cx, |s, _, cx| {
            s.fork_plans.clear();
            s.set_scope(None, None, cx);
            s.task_group = model::TaskGroup::Forks;
            // This card waits on another task and may be below other projects’ ready work.
            s.task_search.update(cx, |i, cx| i.set_text(&task.title, cx));
            s.shared().update(|w| {
                if let Some(p) = w.projects.iter_mut().find(|p| p.name == atlas.name) {
                    *p = atlas.clone();
                    p.forks.insert(0, model::Fork { name: "idle".into(), task_generation: "existing".into(), ..Default::default() });
                }
            });
            cx.notify();
        });
        draw(cx);
        let chose = press_drawn(cx, "new fork").await && press_drawn(cx, "plan in ledger").await;
        let _ = window.update(cx, |s, _, cx| s.menu_filter.update(cx, |i, cx| i.set_text("billing", cx)));
        key(cx, "enter");
        let foreign = drag(cx, &task.title, "task column 1").await;
        let refused = window.update(cx, |s, _, _| s.toast.as_ref().is_some_and(|t| t.text.contains("belongs to ledger"))).unwrap_or_default();
        check("All projects asks where to create and explains a cross-project drop", chose && foreign && refused && staged(cx, 0));
        let idle = drag(cx, &task.title, "task column 2").await;
        let continued = window.update(cx, |s, _, _| {
            s.fork_plans.get(1).is_some_and(|a| a.name == "idle" && a.generation == "existing" && a.ids.len() == 1)
        }).unwrap_or_default();
        let back = drag(cx, &task.title, "task column 0").await;
        check("an idle fork stages an unassigned task until Start and allows moving it back", idle && continued && back && staged(cx, 0));
        let _ = window.update(cx, |s, _, cx| {
            s.fork_plans.clear();
            s.task_search.update(cx, |i, cx| i.set_text("", cx));
            s.task_group = model::TaskGroup::State;
            cx.notify();
        });
        let _ = window.update(cx, |s, _, _| s.shared().update(|w| {
            if let Some(p) = w.projects.iter_mut().find(|p| p.name == "atlas-api") {
                *p = atlas.clone();
            }
        }));
    }
    // The same for a project with no labels and no releases at the smallest window, where a
    // task's panel moves the Backlog chip to the toolbar's second row.
    let was = window.update(cx, |_, window, _| window.viewport_size()).ok();
    let kept = window.update(cx, |s, window, cx| {
        let kept = s.shared().world.lock().unwrap_or_else(|e| e.into_inner()).projects.iter().find(|p| p.name == "dispatch").cloned();
        s.shared().update(|w| {
            if let Some(p) = w.projects.iter_mut().find(|p| p.name == "dispatch") {
                p.releases.clear();
                p.tasks.iter_mut().for_each(|t| t.more.labels.clear());
            }
        });
        s.set_scope(Some("dispatch".into()), None, cx);
        window.resize(gpui::size(px(1180.), px(720.)));
        kept
    });
    // The window takes its new size when the system reports it.
    cx.background_executor().timer(Duration::from_millis(300)).await;
    for _ in 0..4 {
        draw(cx);
    }
    let bare_closed = board_top(cx);
    let _ = window.update(cx, |s, _, cx| s.open_task_titled("Stop a job when its lease expires", cx));
    for _ in 0..4 {
        draw(cx);
    }
    let bare_open = board_top(cx);
    let small = window.update(cx, |s, window, _| s.task.is_some() && window.viewport_size().width <= px(1181.)).unwrap_or(false);
    let _ = window.update(cx, |s, window, cx| {
        s.close_task(cx);
        s.set_scope(None, None, cx);
        if let Some(Some(p)) = kept.as_ref().ok().cloned() {
            s.shared().update(|w| {
                if let Some(at) = w.projects.iter_mut().find(|q| q.name == p.name) {
                    *at = p.clone();
                }
            });
        }
        if let Some(size) = was {
            window.resize(size);
        }
    });
    cx.background_executor().timer(Duration::from_millis(300)).await;
    for _ in 0..4 {
        draw(cx);
    }
    if !small || bare_closed.is_none() || bare_closed != bare_open {
        println!("      small window {small}, closed {bare_closed:?}, open {bare_open:?}");
    }
    check(
        "with no labels and no releases the board starts at one height with a task's panel open or closed",
        small && bare_closed.is_some() && bare_closed == bare_open,
    );
    // Under All projects, the Todo column's Start opens a menu of projects; a project whose agents
    // already work cannot be chosen, an idle one starts. Pressed where they are drawn.
    let _ = window.update(cx, |s, _, _| s.toast = None);
    press_drawn(cx, "queue start").await;
    let menu = window.update(cx, |s, _, _| s.run_menu == Some("queue-projects")).unwrap_or(false);
    // Its entries start agents, so they are guarded: Tab reaches the first, and Shift-Tab from
    // there does not wrap round to the last.
    key(cx, "tab");
    let first = window.update(cx, |_, window, cx| window.focused(cx)).ok().flatten();
    let entry = first.as_ref().is_some_and(crate::controls::guarded);
    key(cx, "shift-tab");
    let stayed = window.update(cx, |s, window, cx| {
        let Some(guard) = s.guard.as_mut() else { return false };
        if !guard.by_key || Some(&guard.at) != first.as_ref() || window.focused(cx) != first {
            return false;
        }
        // Exclude time spent drawing the test window from an immediate Return.
        guard.since = model::now();
        true
    }).unwrap_or(false);
    key(cx, "enter");
    let kept = window.update(cx, |s, _, _| s.run_menu == Some("queue-projects") && s.toast.is_none()).unwrap_or(false);
    if !(menu && entry && stayed && kept) {
        println!("      menu {menu}, entry {entry}, stayed {stayed}, kept {kept}");
    }
    check("Tab reaches the Start menu's first entry, Shift-Tab does not wrap to its last, and Return at once starts nothing", entry && stayed && kept);
    press_drawn(cx, "queue start ledger").await;
    let busy_kept = window.update(cx, |s, _, _| s.run_menu == Some("queue-projects") && s.toast.is_none()).unwrap_or(false);
    press_drawn(cx, "queue start orbit-web").await;
    let started = window
        .update(cx, |s, _, _| s.run_menu.is_none() && s.toast.as_ref().is_some_and(|t| t.text.contains("orbit-web")))
        .unwrap_or(false);
    check("the Todo column's Start lists the projects, and starts only one whose agents are not at work", menu && busy_kept && started);
    let _ = window.update(cx, |s, _, _| s.toast = None);
    // A search that matches no task: one empty state whose button takes the search away.
    let typed = |cx: &mut gpui::AsyncApp| window.update(cx, |s, _, cx| s.task_search.read(cx).content.to_string()).unwrap_or_default();
    let _ = window.update(cx, |s, _, cx| s.task_search.update(cx, |i, cx| i.set_text("zzzz", cx)));
    draw(cx);
    press_drawn(cx, "tasks clear filters").await;
    check("Clear search under a search that matches no task empties the search", typed(cx).is_empty());
    let _ = window.update(cx, |s, _, cx| s.open_task_titled("Store API keys hashed", cx));
    draw(cx);
    press_drawn(cx, "close task").await;
    check("the close button closes the detail", !state(cx).1);
    press_drawn(cx, "rail Network").await;
    check("a click on Network opens the Network page", state(cx).0 == Page::Network);
    let inspected = window.update(cx, |s, _, cx| {
        let event = model::NetEvent {
            request: "POST /backend-api/wham/statsig/bootstrap?client&version".into(),
            aside: false, record: "a41c".into(), t: 0., at: std::time::SystemTime::now(),
            project: "atlas-api".into(), run: "a41c".into(), source: "codex".into(),
            host: "chatgpt.com".into(), port: 443, proto: "Admission".into(), verdict: model::Verdict::Blocked,
            bytes: None, note: model::reason_label("native_broker_request_refused"), unnamed: false,
        };
        s.open_connection(&event, 1, None, cx);
        s.connection.as_ref().is_some_and(|c| !c.review && c.event.request == event.request) && s.blocked_info.is_none()
    }).unwrap_or(false);
    draw(cx);
    snap(cx, "request-details");
    key(cx, "escape");
    check("a sign-in refusal shows the recorded request without offering a site rule",
        inspected && window.update(cx, |s, _, _| s.connection.is_none() && s.blocked.is_none()).unwrap_or(false));

    let activity =
        |cx: &mut gpui::AsyncApp| window.update(cx, |s, _, _| s.showing_activity().then_some(s.activity.view.hosts)).ok().flatten();
    press_drawn(cx, "blocked-count").await;
    check("blocked count opens the activity page", activity(cx) == Some(false));
    key(cx, "cmd-[");
    check("Back restores the network map", activity(cx).is_none() && state(cx).0 == Page::Network);
    key(cx, "cmd-]");
    check("Forward returns to blocked activity", activity(cx) == Some(false));
    press_drawn(cx, "activity search").await;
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
    press_drawn(cx, "page root").await;
    press_drawn(cx, "blocked-host-count").await;
    check("Blocked sites opens the site ranking", activity(cx) == Some(true));
    press_drawn(cx, "activity row 0").await;
    let panel = |cx: &mut gpui::AsyncApp| window.update(cx, |s, _, _| s.blocked.is_some()).unwrap_or(false);
    let opened = panel(cx) && activity(cx) == Some(true);
    key(cx, "escape");
    check("a blocked site's row opens its panel beside the ranking, and Escape closes only the panel", opened && !panel(cx) && activity(cx) == Some(true));
    key(cx, "escape");
    check("Escape returns to the map", activity(cx).is_none() && state(cx).0 == Page::Network);
    let _ = window.update(cx, |s, _, cx| s.open_record("atlas-api", "c2d8", cx));
    send(cx, vec![]);
    press_drawn(cx, "record-denials").await;
    let pinned = activity(cx) == Some(false);
    snap(cx, "one-run");
    key(cx, "cmd-[");
    check(
        "a run's blocked count opens its attempts and Back restores the same record",
        pinned && activity(cx).is_none() && window.update(cx, |s, _, _| s.record.as_ref().is_some_and(|r| r.1 == "c2d8")).unwrap_or(false),
    );
    key(cx, "escape");
    key(cx, "ctrl-7");
    check("cmd-7 opens Boxes", state(cx).0 == Page::Boxes);
    // Boxes: coop's helpers are folded, a click opens a log, and a project's
    // services stop and start.
    let loop_box = "atlas-api-loop-a41c";
    let boxes = |cx: &mut gpui::AsyncApp| {
        window
            .update(cx, |shell, _, _| {
                let w = shell.shared().world.lock().unwrap_or_else(|e| e.into_inner());
                (
                    w.boxes.iter().filter(|b| b.internal).count(),
                    w.boxes.iter().filter(|b| b.group == "atlas-api" && b.is_service()).count(),
                    shell.show_helpers,
                    shell.tail.as_ref().map(|t| t.lines.lock().map(|l| l.len()).unwrap_or(0)),
                    w.boxes.iter().any(|b| b.container == loop_box && b.run.as_deref() == Some("a41c")),
                )
            })
            .unwrap_or((0, 0, true, None, false))
    };
    check("coop's own helper containers start folded away", boxes(cx).0 > 0 && !boxes(cx).2);
    let diagnostics = |cx: &mut gpui::AsyncApp| window.update(cx, |s, _, _| s.diagnostics.open).unwrap_or(false);
    // Show Diagnostics is the last row of the background work list.
    press_drawn(cx, "strip-work").await;
    press_drawn(cx, "boxes diagnostics").await;
    let opened = diagnostics(cx);
    key(cx, "cmd-[");
    let returned = !diagnostics(cx);
    key(cx, "cmd-]");
    let restored = diagnostics(cx);
    // Diagnostics is a page of its own with no parent to press: Back leaves it.
    key(cx, "cmd-[");
    check("Diagnostics opens from the background work list and shares navigation history", opened && returned && restored && !diagnostics(cx));
    // A row opens what co:op kept of its event; a row the table already shows in full opens nothing.
    let checks = crate::ui::Console::ran("Project checks · ledger", "make check", "", &["1 of 214 tests failed"], Some(2));
    crate::diagnostics::stage_demo_events(&checks.text);
    let _ = window.update(cx, |s, _, cx| {
        s.consoles.push(checks.clone());
        s.console = None;
        s.open_diagnostics(cx);
    });
    press_drawn(cx, "diagnostic row Loop").await;
    let inert = window.update(cx, |s, _, _| s.console.is_none()).unwrap_or(false);
    press_drawn(cx, "diagnostic row Project checks").await;
    let shown = window.update(cx, |s, _, _| s.console.as_ref().is_some_and(|c| std::sync::Arc::ptr_eq(c, &checks))).unwrap_or(false);
    check("A Diagnostics row opens the output co:op kept, and a row with none opens nothing", inert && shown);
    let _ = window.update(cx, |s, _, cx| {
        s.remove_console(&checks);
        s.diagnostics.close();
        cx.notify();
    });
    // Background work runs without a tab. Its list in the bottom bar opens a finished action's
    // output in a tab, and opening the list counts as seeing how it ended.
    let broken = crate::ui::Console::ran_ago("Box build · ledger", "", &["exit status 1"], Some(1), 60, 5);
    let _ = window.update(cx, |s, _, cx| {
        s.console = None;
        s.consoles.push(broken.clone());
        cx.notify();
    });
    let relaxed = std::sync::atomic::Ordering::Relaxed;
    let quiet = !broken.work.tab.load(relaxed) && !broken.work.seen.load(relaxed);
    press_drawn(cx, "strip-work").await;
    let seen = broken.work.seen.load(relaxed);
    press_drawn(cx, "work row Box build · ledger").await;
    let opened = window
        .update(cx, |s, _, _| s.console.as_ref().is_some_and(|c| std::sync::Arc::ptr_eq(c, &broken)) && broken.work.tab.load(relaxed))
        .unwrap_or(false);
    check("Background work opens no tab by itself, and its list opens a finished action's output", quiet && seen && opened);
    let _ = window.update(cx, |s, _, cx| {
        s.remove_console(&broken);
        s.toast = None;
        cx.notify();
    });
    // The × on a running command's tab takes the tab away and leaves the command: the list opens
    // its output again, and Stop there ends it on the second press.
    let slow = "Check slow · atlas-api";
    let start = |cx: &mut gpui::AsyncApp| {
        window
            .update(cx, |s, _, cx| {
                let argv = ["sh".to_string(), "-c".into(), "echo first line; exec sleep 300".into()];
                let console = s.start_console(slow, "/tmp", &argv, false, cx);
                if let Some(c) = &console {
                    s.show_console(c.clone(), cx);
                }
                console
            })
            .ok()
            .flatten()
    };
    let ended = |c: &std::sync::Arc<crate::ui::Console>| c.text.lock().unwrap().exit.is_some();
    let printed = |c: &std::sync::Arc<crate::ui::Console>| c.text.lock().unwrap().lines.iter().any(|l| l.contains("first line"));
    let listed = |cx: &mut gpui::AsyncApp, c: &std::sync::Arc<crate::ui::Console>| {
        window.update(cx, |s, _, _| s.background_labels().iter().any(|l| *l == c.label)).unwrap_or(false)
    };
    if let Some(run) = start(cx) {
        draw_until(any, cx, "the command prints", |_| printed(&run)).await;
        press_drawn(cx, &format!("close tab {slow}")).await;
        cx.background_executor().timer(Duration::from_millis(400)).await;
        let away = !run.work.tab.load(relaxed) && window.update(cx, |s, _, _| s.console.is_none()).unwrap_or(false);
        check("closing a running command's tab takes the tab away in one press and the command goes on", away && !ended(&run) && listed(cx, &run));
        press_drawn(cx, "strip-work").await;
        press_drawn(cx, &format!("work row {slow}")).await;
        let back = window.update(cx, |s, _, _| s.console.as_ref().is_some_and(|c| std::sync::Arc::ptr_eq(c, &run))).unwrap_or(false);
        check("the list of background work opens its output again with its earlier lines", back && run.work.tab.load(relaxed) && printed(&run));
        press_drawn(cx, "console stop").await;
        cx.background_executor().timer(Duration::from_millis(400)).await;
        let kept = !ended(&run) && listed(cx, &run);
        // The press came before the tooltip opened, which must not say what one press does.
        check("the armed Stop's tooltip asks for the second press", drawn_box(any, cx, "tip Press again to stop").await.is_some());
        press_drawn(cx, "console stop").await;
        let stopped = draw_until(any, cx, "the command ends", |_| ended(&run)).await;
        check("Stop in a console ends its command on the second press", kept && stopped && !listed(cx, &run));
    } else {
        check("a command starts in a console", false);
    }
    if let Some(run) = start(cx) {
        send(cx, vec![]);
        key(cx, "cmd-w");
        let away = !run.work.tab.load(relaxed) && window.update(cx, |s, _, _| s.console.is_none()).unwrap_or(false);
        check("cmd-w on a running command closes its tab and the command goes on", away && !ended(&run) && listed(cx, &run));
        let _ = window.update(cx, |s, _, cx| s.close_consoles(cx));
        draw_until(any, cx, "the command ends", |_| ended(&run)).await;
    }
    // What closes every tab stops a command whose tab was closed first; one that never had a tab goes on.
    if let Some(run) = start(cx) {
        press_drawn(cx, &format!("close tab {slow}")).await;
        let _ = window.update(cx, |s, _, cx| s.close_consoles(cx));
        let stopped = draw_until(any, cx, "the command ends", |_| ended(&run)).await;
        check("closing every tab stops a running command whose own tab was closed", stopped);
    }
    let login = window.update(cx, |s, _, cx| s.sign_in_console("codex", "/tmp", cx)).ok().flatten();
    if let Some(login) = login {
        send(cx, vec![]);
        key(cx, "cmd-w");
        let folded = window.update(cx, |s, _, _| s.console.is_none()).unwrap_or(false);
        check("cmd-w on a running sign-in folds its output, and its tab and the sign-in stay", folded && login.work.tab.load(relaxed) && !ended(&login) && listed(cx, &login));
        press_drawn(cx, &format!("close tab {}", login.label)).await;
        check("closing a sign-in's tab cancels the sign-in", !listed(cx, &login));
    }
    // A service's state shows once, as its mark: the address stands alone in the middle of the row.
    let server = window
        .update(cx, |s, _, cx| {
            s.demo.update(|w| demo::serve(w, "atlas-api", None, true));
            s.go(Page::Boxes, cx);
            let w = s.shared().world.lock().unwrap();
            w.boxes.iter().find(|b| b.group == "atlas-api" && b.is_dev_server()).map(|b| b.container.clone())
        })
        .ok()
        .flatten()
        .unwrap_or_default();
    let (row, link) = (drawn_box(any, cx, &format!("box-false-{server}")).await, drawn_box(any, cx, &format!("port {server}")).await);
    let middle = matches!((row, link), (Some(r), Some(l)) if (f32::from(r.center().y) - f32::from(l.center().y)).abs() <= 1.5);
    check("a dev server's address stands alone in the middle of its row", middle);
    // A stopped or starting project has one control in its header: only the row's gap, and the
    // button's border, is before the button.
    let _ = window.update(cx, |s, _, cx| {
        s.demo.update(|w| demo::serve(w, "atlas-api", None, false));
        cx.notify();
    });
    let start = drawn_box(any, cx, "start-services atlas-api").await;
    let space = drawn_box(any, cx, "group space atlas-api").await;
    let alone = |space: Option<gpui::Bounds<gpui::Pixels>>, button: Option<gpui::Bounds<gpui::Pixels>>| {
        matches!((space, button), (Some(s), Some(b)) if f32::from(b.left()) - f32::from(s.right()) <= theme::SPACE_8 + 2.)
    };
    check("a stopped project's header shows its Start button alone", alone(space, start));
    // With no container list nobody knows the state, and no button says so: the chip does.
    let _ = crate::controls::take_place("services unknown atlas-api");
    send(cx, vec![]);
    let known = crate::controls::take_place("services unknown atlas-api").is_none();
    let down = |cx: &mut gpui::AsyncApp, down: bool| {
        let _ = window.update(cx, |s, _, cx| {
            s.shared().world.lock().unwrap_or_else(|e| e.into_inner()).runtime_down = down;
            cx.notify();
        });
    };
    down(cx, true);
    let unknown = drawn_box(any, cx, "services unknown atlas-api").await.is_some();
    down(cx, false);
    check("a project's header says Unknown while the containers cannot be read, and only then", known && unknown);
    let dir = window
        .update(cx, |s, _, _| views::preview::folder(&s.shared().world.lock().unwrap(), "atlas-api", None).unwrap_or_default())
        .unwrap_or_default();
    let starting = crate::ui::Console::staged(&start::console_label("atlas-api", None), &dir, &["Dev server"], None);
    let _ = window.update(cx, |s, _, cx| {
        s.consoles.push(starting.clone());
        cx.notify();
    });
    let output = drawn_box(any, cx, "services output atlas-api").await;
    let space = drawn_box(any, cx, "group space atlas-api").await;
    press_drawn(cx, "services output atlas-api").await;
    let opened = window.update(cx, |s, _, _| s.console.as_ref().is_some_and(|c| std::sync::Arc::ptr_eq(c, &starting))).unwrap_or(false);
    check("a starting project's header shows the output's button alone, which opens the output", alone(space, output) && opened);
    let _ = window.update(cx, |s, _, cx| {
        s.remove_console(&starting);
        cx.notify();
    });
    // Rows and their buttons are pressed where they were last drawn, by name, so a layout change
    // never moves a press onto another control.
    let place = |cx: &mut gpui::AsyncApp, key: &str| {
        let _ = crate::controls::take_place(key);
        send(cx, vec![]);
        crate::controls::take_place(key)
    };
    press_drawn(cx, &format!("box-stop {loop_box}")).await;
    let armed = |cx: &mut gpui::AsyncApp| window.update(cx, |s, _, _| s.delete_waits(&format!("box:{loop_box}"))).unwrap_or(false);
    check("Stop opens the selected loop’s confirmation", armed(cx));
    key(cx, "tab");
    let focused = window.update(cx, |_, w, _| crate::controls::focused_tip(w).map(|t| t.0)).ok().flatten();
    check("Tab focuses the loop’s Stop choice", focused.as_deref() == Some("Stops the loop now. Its task stays in progress."));
    key(cx, "escape");
    let dismissed = |cx: &mut gpui::AsyncApp| window.update(cx, |s, _, _| s.delete_armed.is_none()).unwrap_or(false);
    check("Escape dismisses the Stop confirmation", dismissed(cx));
    key(cx, "enter");
    // Other simulated runs can finish while Diagnostics is open.
    check("Return after Escape keeps the selected loop running", dismissed(cx) && boxes(cx).4);
    // The row's name, left of its figures and its stop button.
    if let Some(row) = place(cx, &format!("box-false-{loop_box}")) {
        click(cx, f32::from(row.left()) + 120., f32::from(row.center().y));
    }
    snap(cx, "boxes-log");
    check("a click on a container opens the end of its log", boxes(cx).3.is_some_and(|lines| lines > 0));
    // The log's box, and its text where the box shows it.
    let log_box = |cx: &mut gpui::AsyncApp| window.update(cx, |s, _, _| s.scroll("container-log").handle.bounds()).unwrap_or_default();
    let log_box_now = log_box(cx);
    send(
        cx,
        vec![PlatformInput::Scroll(gpui::ScrollEvent {
            position: log_box_now.center(),
            delta: gpui::ScrollDelta::Pixels(point(px(0.), px(200.))),
            modifiers: Modifiers::default(),
            touch_phase: gpui::TouchPhase::Moved,
            source: Default::default(),
        })],
    );
    // Inside the first letters of the line in the middle of the text the box shows.
    let shown = place(cx, "container log text").and_then(|text| Some(text.intersect(&log_box(cx))).filter(|b| b.size.height > px(0.)).map(|b| (text, b)));
    let position = shown.map(|(text, b)| point(text.left() + px(8.), b.center().y)).unwrap_or_default();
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
    press_drawn(cx, "log-end 2").await;
    check(
        "a scrolled log counts incoming lines until its newest-line arrow",
        paused == Some(3) && unread(cx).is_none() && selected(cx).is_empty(),
    );
    // A page up from the newest line, then a page down, move the log by its height.
    let log_y = |cx: &mut gpui::AsyncApp| window.update(cx, |s, _, _| f32::from(s.scroll("container-log").handle.offset().y)).unwrap_or(0.);
    let bottom = log_y(cx);
    press_drawn(cx, "log-prev 2").await;
    let up = log_y(cx);
    press_drawn(cx, "log-next 2").await;
    let down = log_y(cx);
    check("the log's page-up and page-down arrows move it by a page", up > bottom + 50. && down < up - 50.);
    // The log is one Tab stop: Page Up and End scroll it, Return puts the caret in its text and
    // Escape comes back to the log.
    let stop = window.update(cx, |s, window, cx| {
        let stop = s.scroll_stop("container-log", cx);
        window.focus(&stop, cx);
        cx.notify();
        stop
    });
    send(cx, vec![]);
    let before = log_y(cx);
    key(cx, "pageup");
    let paged = log_y(cx);
    key(cx, "end");
    let ended = log_y(cx);
    key(cx, "enter");
    send(cx, vec![]);
    let in_text = window
        .update(cx, |s, window, cx| s.output_field("container-log").is_some_and(|f| gpui::Focusable::focus_handle(f.read(cx), cx).is_focused(window)))
        .unwrap_or(false);
    key(cx, "escape");
    send(cx, vec![]);
    let back = stop.is_ok_and(|stop| window.update(cx, |_, window, _| stop.is_focused(window)).unwrap_or(false));
    check(
        "a log is one Tab stop: Page Up and End scroll it, Return goes into its text and Escape comes back",
        paged > before + 50. && ended < paged - 50. && in_text && back,
    );
    let _ = window.update(cx, |shell, _, cx| {
        shell.close_log();
        cx.notify();
    });
    if let Some(at) = place(cx, "stop-services atlas-api").map(|b| b.center()) {
        click(cx, f32::from(at.x), f32::from(at.y));
    }
    check(
        "Stop services stops a project's services",
        boxes(cx).1 == 0
            && window.update(cx, |shell, _, _| shell.toast.as_ref().is_some_and(|t| t.text.contains("Stopped"))).unwrap_or(false),
    );
    // A success waits behind a failure that is still on screen, and shows once it goes.
    let was = window.update(cx, |shell, _, _| (shell.toast.take(), shell.toast_next.take())).ok();
    let kept = window
        .update(cx, |shell, _, cx| {
            shell.warn("A", cx);
            shell.say("B", cx);
            let kept = shell.toast.as_ref().is_some_and(|t| t.text == "A") && shell.toast_next.as_ref().is_some_and(|t| t.text == "B");
            shell.toast = None;
            kept
        })
        .unwrap_or(false);
    let shown = draw_until(any, cx, "the waiting success on screen", |cx| {
        window.update(cx, |shell, _, _| shell.toast.as_ref().is_some_and(|t| t.text == "B") && shell.toast_next.is_none()).unwrap_or(false)
    })
    .await;
    if let Some((toast, next)) = was {
        let _ = window.update(cx, |shell, _, _| (shell.toast, shell.toast_next) = (toast, next));
    }
    check("a success does not replace a failure toast that is still on screen, and shows after it", kept && shown);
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
    let asked = |cx: &mut gpui::AsyncApp| {
        window
            .update(cx, |shell, _, _| {
                let open = views::network::services_panel_open(shell);
                let review = shell.start_review.as_ref().map(|s| s.review()).unwrap_or_default();
                (open, review.question, review.parts.iter().any(|p| p.rows.iter().any(|r| r.text.contains("atlas-api-shared-pgdata"))))
            })
            .unwrap_or_default()
    };
    let first = asked(cx);
    check(
        "Start services asks about the volumes in the panel, not in a terminal",
        first.0 && first.1.as_deref() == Some(start::VOLUMES_QUESTION) && first.2 && boxes(cx).1 == 0 && !transcript(cx).0.contains("[y/N]"),
    );
    // The panel sits beside the Boxes table, which ends left of it and scrolls sideways.
    let _ = window.update(cx, |shell, _, cx| shell.go(Page::Boxes, cx));
    send(cx, vec![]);
    let beside = window
        .update(cx, |shell, window, _| {
            let table = shell.scroll("box-columns").handle.bounds();
            let edge = f32::from(window.viewport_size().width) - crate::controls::PANEL_WIDTH;
            !shell.net_modal.get() && table.size.width > px(0.) && f32::from(table.right()) <= edge + 0.5
        })
        .unwrap_or(false);
    check("the Boxes table ends left of the services panel and nothing is covered", beside);
    let _ = window.update(cx, |shell, _, cx| shell.answer_services(true, cx));
    let second = asked(cx);
    let _ = window.update(cx, |shell, _, cx| shell.answer_services(false, cx));
    send(cx, vec![]);
    // The start runs in the background: its output opens from the list in the bottom bar.
    let tabless = window.update(cx, |shell, _, _| shell.console.is_none()).unwrap_or(false);
    press_drawn(cx, "strip-work").await;
    press_drawn(cx, "work row Services · atlas-api").await;
    let started = transcript(cx);
    check(
        "answering in the panel starts the services without a tab, and its output from the list shows only theirs",
        tabless
            && second.1.as_deref() == Some(start::FILES_QUESTION)
            && boxes(cx).1 > 0
            && started.1.contains("Services ready")
            && !started.1.contains("[y/N]")
            && window.update(cx, |shell, _, _| shell.start_review.is_none()).unwrap_or(false),
    );
    // Start dev server: coop up --serve's review in the same panel, its command and a restart.
    let _ = window.update(cx, |shell, _, cx| shell.services("atlas-api", "", ui::ServiceAction::Serve, cx));
    send(cx, vec![]);
    let serving = |cx: &mut gpui::AsyncApp| {
        window
            .update(cx, |shell, _, _| {
                let open = views::network::services_panel_open(shell);
                let review = shell.start_review.as_ref().map(|s| s.review()).unwrap_or_default();
                let command = review.parts.first().is_some_and(|p| p.title == "Dev server" && p.rows[0].mark == '$' && p.rows[0].text.starts_with("npm run dev"));
                (open, review.question, command)
            })
            .unwrap_or_default()
    };
    let first = serving(cx);
    let _ = window.update(cx, |shell, _, cx| shell.answer_services(true, cx));
    let restart = serving(cx);
    let _ = window.update(cx, |shell, _, cx| shell.answer_services(false, cx));
    send(cx, vec![]);
    press_drawn(cx, "strip-work").await;
    press_drawn(cx, "work row Services · atlas-api").await;
    let started = window
        .update(cx, |shell, _, _| {
            let console = shell.console.as_ref().map(|c| (c.title.clone(), c.text.lock().unwrap().lines.join("\n"))).unwrap_or_default();
            shell.start_review.is_none() && console.0 == "coop up --serve" && console.1.contains("Dev server: npm run dev") && !console.1.contains("[y/N]")
        })
        .unwrap_or(false);
    check(
        "Start dev server shows its command and asks about the restart in the panel, then runs in the console",
        first.0
            && first.2
            && first.1.as_deref() == Some(start::FILES_QUESTION)
            && restart.1.as_deref().is_some_and(|q| q.starts_with("Restart uses.auth?"))
            && started,
    );
    // The dev server writes to the same console: it prints coop's refusal heading and its own words
    // and exits. The panel reopens with the app's words only.
    let planted = "Answer yes to the secret files to continue.";
    let _ = window.update(cx, |shell, _, cx| {
        shell.go(Page::Boxes, cx);
        if let Some(console) = &shell.console {
            let mut text = console.text.lock().unwrap();
            text.lines.extend(["✗ Services were not started".to_string(), format!("  {planted}")]);
            text.exit = Some(1);
        }
    });
    send(cx, vec![]);
    let reopened = window
        .update(cx, |shell, _, _| {
            let review = shell.start_review.as_ref().map(|s| s.review()).unwrap_or_default();
            views::network::services_panel_open(shell)
                && review.after == [start::NOT_STARTED, start::REFUSED_DETAIL]
                && !review.after.iter().any(|l| l.contains(planted))
        })
        .unwrap_or(false);
    check("a refused dev server start reopens the panel in the app's words, with no console text", reopened);
    let _ = window.update(cx, |shell, _, cx| shell.close_services(cx));
    // Start preview on Overview, pressed where it was drawn: the same review beside Overview, then
    // Stop preview, which stops on its second press only. A fork the app does not know starts nothing.
    let press = |cx: &mut gpui::AsyncApp, name: &str| {
        send(cx, vec![]);
        let at = window.update(cx, |s, _, _| s.scroll(name).handle.bounds()).ok().filter(|b| b.size.width > px(0.));
        if let Some(b) = at {
            click(cx, f32::from(b.center().x), f32::from(b.center().y));
        }
        send(cx, vec![]);
        at.is_some()
    };
    let previewing = |cx: &mut gpui::AsyncApp| {
        window
            .update(cx, |shell, _, _| views::preview::running(&shell.shared().world.lock().unwrap(), "atlas-api", None))
            .unwrap_or(false)
    };
    let scope = window.update(cx, |shell, _, _| (shell.scope.project.clone(), shell.scope.run.clone())).unwrap_or_default();
    let _ = window.update(cx, |shell, _, cx| {
        shell.close_consoles(cx);
        shell.demo.update(|w| demo::serve(w, "atlas-api", None, false));
        shell.set_scope(Some("atlas-api".into()), None, cx);
        shell.go(Page::Overview, cx);
    });
    let started = press(cx, "preview-start");
    let beside = window
        .update(cx, |shell, _, _| shell.page == Page::Overview && shell.start_review_here() && views::network::services_panel_open(shell))
        .unwrap_or(false);
    let _ = window.update(cx, |shell, _, cx| {
        shell.answer_services(true, cx);
        shell.answer_services(true, cx);
    });
    send(cx, vec![]);
    let serving = previewing(cx);
    press_drawn(cx, "strip-work").await;
    press_drawn(cx, "work row Services · atlas-api").await;
    let console = window.update(cx, |shell, _, _| shell.console.as_ref().map(|c| c.label.clone())).ok().flatten();
    let first = press(cx, "preview-stop");
    let armed = previewing(cx);
    check("the armed Stop preview's tooltip asks for the second press", drawn_box(any, cx, "tip Press again to stop it").await.is_some());
    let second = press(cx, "preview-stop");
    let stopped = !previewing(cx);
    let _ = window.update(cx, |shell, _, cx| shell.start_preview("atlas-api", Some("no-such-fork"), cx));
    let unknown = window.update(cx, |shell, _, _| shell.start_review.is_none()).unwrap_or(false);
    check(
        "Start preview on Overview asks beside the page and runs in its console; Stop preview needs a second press",
        started && beside && serving && console.as_deref() == Some("Services · atlas-api") && first && armed && second && stopped && unknown,
    );
    // A preview whose network access waits opens that approval at once and keeps the start: a
    // Decline starts nothing, even after a later yes; an Approve goes back to the page Start was
    // pressed on and reads the start's own review there. The demo's ledger waits.
    let kept = window
        .update(cx, |shell, _, _| shell.shared().world.lock().ok().and_then(|w| w.project("ledger").map(|p| (p.policy.clone(), p.unapproved.clone()))))
        .ok()
        .flatten();
    let restore = |cx: &mut gpui::AsyncApp| {
        let kept = kept.clone();
        let _ = window.update(cx, |shell, _, _| {
            shell.demo.update(|w| {
                if let (Some(p), Some((policy, unapproved))) = (w.projects.iter_mut().find(|p| p.name == "ledger"), kept) {
                    (p.policy, p.unapproved) = (policy, unapproved);
                }
            })
        });
    };
    // ledger's request was approved earlier in this run: a new rule waits again.
    let stage_waiting = |cx: &mut gpui::AsyncApp| {
        let _ = window.update(cx, |shell, _, _| {
            shell.demo.update(|w| {
                if let Some(policy) = w.projects.iter_mut().find(|p| p.name == "ledger").and_then(|p| p.policy.as_mut()) {
                    let rule = model::Rule { host: "api.stripe.com".into(), ports: vec![443], proto: "TCP".into(), agent: String::new(), pending: true };
                    policy.pending = Some(model::Pending {
                        headline: "New runs need your approval".into(),
                        reason: "Network rules changed since your last approval.".into(),
                        add: vec![rule],
                        ..Default::default()
                    });
                }
            })
        });
    };
    let press_preview = |cx: &mut gpui::AsyncApp| {
        stage_waiting(cx);
        let _ = window.update(cx, |shell, _, cx| {
            shell.set_scope(Some("ledger".into()), None, cx);
            shell.go(Page::Overview, cx);
            shell.start_preview("ledger", None, cx);
        });
        send(cx, vec![]);
        window
            .update(cx, |shell, _, _| {
                shell.page == Page::Network && shell.approval.as_deref() == Some("ledger") && shell.approval_fork.is_none() && shell.start_review.is_none()
            })
            .unwrap_or(false)
    };
    let opened = press_preview(cx);
    let _ = window.update(cx, |shell, _, cx| shell.answer_approval(false, cx));
    send(cx, vec![]);
    let _ = window.update(cx, |shell, _, cx| {
        shell.review_approval(cx);
        shell.answer_approval(true, cx);
    });
    send(cx, vec![]);
    let declined = window.update(cx, |shell, _, _| shell.page == Page::Network && shell.start_review.is_none()).unwrap_or(false);
    restore(cx);
    let _ = window.update(cx, |shell, _, cx| shell.close_approval(cx));
    let reopened = press_preview(cx);
    let _ = window.update(cx, |shell, _, cx| shell.answer_approval(true, cx));
    send(cx, vec![]);
    let went_on = window
        .update(cx, |shell, _, _| {
            shell.page == Page::Overview
                && shell.approval.is_none()
                && shell.start_review.as_ref().is_some_and(|s| s.project == "ledger" && s.fork.is_none())
                && shell.start_review_here()
        })
        .unwrap_or(false);
    let _ = window.update(cx, |shell, _, cx| shell.close_services(cx));
    // The skip of the window's own check was for that one start: the next press checks again.
    let checks_again = press_preview(cx);
    // Closing the panel the way a scope change does drops the start: a later yes starts nothing.
    let _ = window.update(cx, |shell, _, cx| {
        shell.clear_network_panel();
        shell.open_approval("ledger", cx);
    });
    send(cx, vec![]);
    let _ = window.update(cx, |shell, _, cx| shell.answer_approval(true, cx));
    send(cx, vec![]);
    let cleared = window.update(cx, |shell, _, _| shell.page == Page::Network && shell.start_review.is_none()).unwrap_or(false);
    // Another project's approval drops it too: the waiting project's later yes starts nothing.
    let other = press_preview(cx);
    let _ = window.update(cx, |shell, _, cx| shell.open_approval("atlas-api", cx));
    send(cx, vec![]);
    let _ = window.update(cx, |shell, _, cx| {
        shell.answer_approval(true, cx);
        shell.open_approval("ledger", cx);
    });
    send(cx, vec![]);
    let _ = window.update(cx, |shell, _, cx| shell.answer_approval(true, cx));
    send(cx, vec![]);
    let elsewhere = window.update(cx, |shell, _, _| shell.page == Page::Network && shell.start_review.is_none()).unwrap_or(false);
    let _ = window.update(cx, |shell, _, cx| shell.close_approval(cx));
    restore(cx);
    let all = [opened, declined, reopened, went_on, checks_again, cleared, other, elsewhere];
    check(
        "Start preview with network access waiting opens the approval; Decline, a cleared panel or another project's yes starts nothing; Approve goes on once",
        all.iter().all(|ok| *ok),
    );
    if !all.iter().all(|ok| *ok) {
        println!("      opened, declined, reopened, went on, checks again, cleared, other, elsewhere: {all:?}");
    }
    let _ = window.update(cx, |shell, _, cx| shell.set_scope(scope.0, scope.1, cx));
    let _ = window.update(cx, |shell, _, cx| shell.close_consoles(cx));
    key(cx, "ctrl-4");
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
    // The fork's Start preview, pressed where Review drew it: the review beside the page names the
    // fork and its console tab too, and Stop preview stops it on a second press. An agent's offer
    // draws a button only for a fork of that name.
    let fork_previewing = |cx: &mut gpui::AsyncApp| {
        window
            .update(cx, |shell, _, _| views::preview::running(&shell.shared().world.lock().unwrap(), "atlas-api", Some("quota")))
            .unwrap_or(false)
    };
    let started = press(cx, "preview-start");
    let asked = window
        .update(cx, |shell, _, _| shell.start_review.as_ref().is_some_and(|s| s.fork.as_deref() == Some("quota")) && shell.start_review_here())
        .unwrap_or(false);
    let _ = window.update(cx, |shell, _, cx| {
        shell.answer_services(true, cx);
        shell.answer_services(true, cx);
    });
    send(cx, vec![]);
    let serving = fork_previewing(cx) && !previewing(cx);
    press_drawn(cx, "strip-work").await;
    press_drawn(cx, "work row Preview · atlas-api · fork quota").await;
    let console = window.update(cx, |shell, _, _| shell.console.as_ref().map(|c| c.label.clone())).ok().flatten();
    let first = press(cx, "preview-stop");
    let armed = fork_previewing(cx);
    let second = press(cx, "preview-stop");
    let stopped = !fork_previewing(cx);
    let offers = window
        .update(cx, |shell, _, _| {
            let dir = shell.shared().world.lock().unwrap().project("atlas-api").map(|p| p.path.clone()).unwrap_or_default();
            shell.offer_names_fork(&dir, "quota") && !shell.offer_names_fork(&dir, "no-such-fork") && !shell.offer_names_fork(&dir, "csv-export")
        })
        .unwrap_or(false);
    check(
        "a fork's Start preview on Review asks about the fork and runs in its own console; an offer names only that project's forks",
        started && asked && serving && console.as_deref() == Some("Preview · atlas-api · fork quota") && first && armed && second && stopped && offers,
    );
    let _ = window.update(cx, |shell, _, cx| shell.close_consoles(cx));

    press_drawn(cx, "tab Commits").await;
    press_drawn(cx, "commit row 0").await;
    draw_until(any, cx, "the fork commit", |cx| window.update(cx, |s, _, _| s.fork_commit.is_some()).unwrap_or(false)).await;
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
    // Where the diff draws its code and its file headers now: the middle of its drawn lines, and
    // the topmost header, which is the pinned one.
    let drawn = |cx: &mut gpui::AsyncApp, prefix: &str| {
        let _ = crate::controls::take_places(prefix);
        send(cx, vec![]);
        let mut drawn = crate::controls::take_places(prefix);
        drawn.sort_by(|a, b| f32::from(a.1.top()).total_cmp(&f32::from(b.1.top())));
        drawn
    };
    // The middle drawn line of the rows in `of`.
    let code = |cx: &mut gpui::AsyncApp, of: std::ops::Range<usize>| {
        let lines: Vec<_> = drawn(cx, "diff line ").into_iter().filter(|(ix, _)| ix.parse().is_ok_and(|ix| of.contains(&ix))).collect();
        lines.get(lines.len() / 2).map(|(_, b)| b.center()).unwrap_or_default()
    };
    let header = |cx: &mut gpui::AsyncApp| drawn(cx, "viewed ").first().map(|(_, b)| b.center()).unwrap_or_default();
    let scroll_diff = |cx: &mut gpui::AsyncApp, position, delta| {
        send(
            cx,
            vec![PlatformInput::Scroll(gpui::ScrollEvent {
                position,
                delta: gpui::ScrollDelta::Pixels(point(px(0.), px(delta))),
                modifiers: Modifiers::default(),
                touch_phase: gpui::TouchPhase::Moved,
                source: Default::default(),
            })],
        );
        send(cx, vec![]);
        window.update(cx, |s, _, _| s.diff_rows.logical_scroll_top().item_ix).unwrap_or_default()
    };
    let spot = code(cx, 0..usize::MAX);
    let first = scroll_diff(cx, spot, -150.);
    let spot = header(cx);
    let second = scroll_diff(cx, spot, -48.);
    snap(cx, "pinned");
    check("wheel over a pinned file header keeps scrolling the code", first > 0 && second > first);
    let first_file = window.update(cx, |s, _, _| s.open_files().first().map(|f| f.row)).ok().flatten().unwrap_or_default();
    press_drawn(cx, &format!("viewed {first_file}")).await;
    check(
        "Viewed on a pinned header folds only that file without opening a comment underneath",
        window
            .update(cx, |s, _, _| s.composing.is_none() && s.open_files().first().is_some_and(|f| s.is_viewed(f) && s.is_folded(f)))
            .unwrap_or(false),
    );
    press_drawn(cx, &format!("viewed {first_file}")).await;
    let spot = code(cx, 0..usize::MAX);
    scroll_diff(cx, spot, 600.);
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
    // Collapse all files in the fork's diff bar folds every file; a second press opens them all.
    let fold_all = async |cx: &mut gpui::AsyncApp| {
        press_drawn(cx, "diff fold all").await;
        window.update(cx, |s, _, _| s.open_files().iter().map(|f| s.is_folded(f)).collect::<Vec<_>>()).unwrap_or_default()
    };
    let shut = fold_all(cx).await;
    let opened = fold_all(cx).await;
    check(
        "Collapse all files over a fork's diff folds every file, and a second press opens them",
        !shut.is_empty() && shut.iter().all(|f| *f) && opened.iter().all(|f| !*f),
    );
    // With wrap off, a sideways wheel over the first file's code moves only that file's code, and
    // an up-down one still moves the list.
    let spot = code(cx, 0..usize::MAX);
    scroll_diff(cx, spot, 4000.);
    let first_rows = window.update(cx, |s, _, _| s.open_files().first().map(|f| f.row..f.end)).ok().flatten().unwrap_or_default();
    let wheel_at = |cx: &mut gpui::AsyncApp, by: (f32, f32)| {
        let position = code(cx, first_rows.clone());
        send(
            cx,
            vec![PlatformInput::Scroll(gpui::ScrollEvent {
                position,
                delta: gpui::ScrollDelta::Pixels(point(px(by.0), px(by.1))),
                modifiers: Modifiers::default(),
                touch_phase: gpui::TouchPhase::Moved,
                source: Default::default(),
            })],
        );
        send(cx, vec![]);
        window.update(cx, |s, _, _| (s.diff_sideways.moved(), s.diff_rows.logical_scroll_top().item_ix)).unwrap_or_default()
    };
    let top = window.update(cx, |s, _, _| s.diff_rows.logical_scroll_top().item_ix).unwrap_or_default();
    // A new gesture after the list's: the pointer stays where it was, so only a pause ends that one.
    cx.background_executor().timer(Duration::from_millis(450)).await;
    let (moved, after_sideways) = wheel_at(cx, (-120., 0.));
    snap(cx, "diff-sideways");
    // A new gesture: the wheel rule ends the sideways one after a pause.
    cx.background_executor().timer(Duration::from_millis(450)).await;
    let (_, after_down) = wheel_at(cx, (0., -150.));
    check(
        "a sideways wheel scrolls one file's long lines and an up-down wheel still scrolls the diff",
        moved && after_sideways == top && after_down > top,
    );

    // Land a fork: run its checks, merge it with the two-press confirm, then
    // sign what another project's loop left unsigned.
    // Until the command ends and the window has settled it: said how it went, and after a
    // merge moved on to the branch. A check reads both.
    let wait_op = async |cx: &mut gpui::AsyncApp| {
        let until = std::time::Instant::now() + Duration::from_secs(18);
        while !window.update(cx, |shell, _, _| !shell.op_running() && shell.op_settled()).unwrap_or(false) {
            if std::time::Instant::now() > until {
                println!("     not settled after 18 s: the running command");
                break;
            }
            cx.background_executor().timer(Duration::from_millis(50)).await;
        }
        window.update(cx, |shell, _, _| shell.op.as_ref().and_then(|op| op.state.lock().ok().and_then(|s| s.exit))).ok().flatten()
    };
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
    // Remove the seeded pass. This is the first visit to a ready, unchecked fork.
    let _ = window.update(cx, |shell, _, cx| {
        shell.check_runs.remove(&(true, "atlas-api".into(), "quota".into()));
        shell.tab = ui::Tab::Summary;
        cx.notify();
    });
    send(cx, Vec::new());
    snap(cx, "checks-due");
    press_drawn(cx, "fork primary").await;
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
    // The main button keeps the handle focus returns to after its card, and stays a Tab stop:
    // Tab reaches it, and from the stop before it (Start preview) Tab lands on it again.
    let reached = tab_onto(cx, "tab", 0);
    key(cx, "shift-tab");
    let left = window.update(cx, |s, window, _| !s.confirm_opener[0].is_focused(window)).unwrap_or(false);
    key(cx, "tab");
    let back = window.update(cx, |s, window, _| s.confirm_opener[0].is_focused(window)).unwrap_or(false);
    check("Tab reaches the fork's Merge button, from the stop before it too", reached && left && back);
    // Shift-Tab onto a row below a list's fold scrolls the list once to show the row whole, and
    // the wheel then moves the list away again. On Review the stop before Start preview is the
    // list pane's last row; on Network, Shift-Tab from no focus reaches the last of Past runs,
    // below the page's fold. (A click never scrolls: `controls` tests that.)
    {
        let inside = |row: Option<gpui::Bounds<gpui::Pixels>>, view: gpui::Bounds<gpui::Pixels>| {
            row.is_some_and(|r| r.top() >= view.top() && r.bottom() <= view.bottom())
        };
        let last = |prefix: &str| {
            crate::controls::take_places(prefix).into_iter().max_by_key(|(i, _)| i.parse::<usize>().unwrap_or(0)).map(|(_, b)| b)
        };
        let landing = window.update(cx, |s, _, _| s.scroll("landing").handle).unwrap_or_default();
        key(cx, "shift-tab");
        key(cx, "shift-tab");
        send(cx, Vec::new());
        let revealed = landing.offset().y;
        // The last row of the list is its last repository's folded Shipped row.
        let shown = revealed < px(0.) && inside(last("landing fold "), landing.bounds());
        if !shown { println!("      offset {revealed:?}, view {:?}", landing.bounds()); }
        let wheel = PlatformInput::Scroll(gpui::ScrollEvent {
            position: landing.bounds().center(),
            delta: gpui::ScrollDelta::Pixels(point(px(0.), px(200.))),
            modifiers: Modifiers::default(),
            touch_phase: gpui::TouchPhase::Moved,
            source: Default::default(),
        });
        send(cx, vec![wheel]);
        send(cx, Vec::new());
        send(cx, Vec::new());
        let away = landing.offset().y > revealed;
        check("Shift-Tab onto Review's last list row scrolls it into view, and the wheel moves away again", shown && away);
        landing.set_offset(point(px(0.), px(0.)));
        let was = window.update(cx, |shell, _, cx| (std::mem::take(&mut shell.scope), shell.go(Page::Network, cx)).0).unwrap_or_default();
        send(cx, Vec::new());
        send(cx, Vec::new());
        let page = window.update(cx, |s, _, _| s.scroll("network").handle).unwrap_or_default();
        let _ = cx.update_window(any, |_, window, cx| window.blur(cx));
        // The bottom bar's background work control is the window's last stop, one more to pass.
        for _ in 0..4 {
            key(cx, "shift-tab");
        }
        send(cx, Vec::new());
        check(
            "Shift-Tab onto Network's last past run scrolls the page to show it",
            page.offset().y < px(0.) && inside(last("net run "), page.bounds()),
        );
        page.set_offset(point(px(0.), px(0.)));
        let _ = window.update(cx, |shell, _, cx| {
            shell.scope = was;
            shell.go(Page::Review, cx);
        });
        send(cx, Vec::new());
        check("Tab goes back to the fork's Merge button", tab_onto(cx, "tab", 0));
    }
    press_drawn(cx, "fork primary").await;
    check("Merge asks before it merges", window.update(cx, |shell, _, _| shell.confirm_merge && !shell.op_running()).unwrap_or(false));
    send(cx, Vec::new());
    check("the merge question focuses its Merge button", window.update(cx, |s, window, _| s.confirm_focus.is_focused(window)).unwrap_or(false));
    key(cx, "escape");
    send(cx, Vec::new());
    check(
        "Escape closes the merge question and focus goes back to the button that opened it",
        window.update(cx, |s, window, _| !s.confirm_merge && s.confirm_opener[0].is_focused(window)).unwrap_or(false),
    );
    // The project's sparse checkout changed after the review: the question says so.
    let _ = window.update(cx, |s, _, cx| {
        let text = demo::review_text(&s.shared().world.lock().unwrap_or_else(|e| e.into_inner()), "atlas-api", "quota");
        let sparse = model::SparseCheckout { digest: "d1".into(), changed: true, left_out: vec!["docs/quota.md".into()], left_out_count: 1 };
        s.review = Some(std::sync::Arc::new(model::ForkReview { sparse: Some(sparse), ..model::parse_review(&text) }));
        cx.notify();
    });
    send(cx, Vec::new());
    press_drawn(cx, "fork primary").await;
    check("the merge question says that the sparse checkout changed", drawn_at(any, cx, "merge sparse").await.is_some());
    snap(cx, "merge-sparse");
    // A merge that co:op refused, as for such a change, reads the review again.
    let again = window
        .update(cx, |s, _, cx| {
            let op = model::Op {
                kind: model::OpKind::Merge,
                project: "atlas-api".into(),
                target: "quota".into(),
                projects: vec!["atlas-api".into()],
                started: std::time::SystemTime::now(),
                basis: String::new(),
                size: (0, 0),
                state: Default::default(),
            };
            op.end(1);
            let was = (s.op.replace(std::sync::Arc::new(op)), s.op_settled);
            s.op_settled = false;
            s.settle_op(cx);
            (s.op, s.op_settled) = was;
            s.toast = None;
            cx.notify();
            s.review.as_ref().is_some_and(|r| r.sparse.is_none()) && !s.confirm_merge
        })
        .unwrap_or(false);
    check("a refused merge reads the fork's review again", again);
    send(cx, Vec::new());
    press_drawn(cx, "fork primary").await;
    snap(cx, "merge-confirm");
    let merge_go = drawn_box(any, cx, "merge go").await;
    let contrast = ring_contrast(cx, merge_go);
    check(&format!("the focus ring on an amber button stands apart from its fill ({contrast:.1}:1)"), contrast >= 3.);
    press_drawn(cx, "merge go").await;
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
    // A board shortcut must wait for a real fork before opening the confirmation.
    let safe = window.update(cx, |s, _, cx| {
        s.open_fork_review("atlas-api", "quota", true, cx);
        let gone = !s.confirm_discard;
        s.open_fork_review("orbit-web", "calendar", true, cx);
        gone && s.confirm_discard && !s.op_running()
    }).unwrap_or(false);
    send(cx, Vec::new());
    check(
        "the fork shortcut ignores a vanished fork and focuses Cancel for a current one",
        safe && window.update(cx, |s, window, _| s.confirm_focus.is_focused(window)).unwrap_or(false),
    );
    key(cx, "escape");
    send(cx, Vec::new());
    // A fork whose loop failed: the header offers Restart loop, and the menu still lists Merge…,
    // disabled with its reason, so a press leaves the menu open and asks nothing.
    let _ = window.update(cx, |shell, _, cx| shell.open_fork("orbit-web", "calendar", cx));
    send(cx, Vec::new());
    press_drawn(cx, "merge-more arrow").await;
    let merge_row = drawn_at(any, cx, "fork menu merge").await;
    if let Some(at) = merge_row {
        click(cx, f32::from(at.x), f32::from(at.y));
    }
    let waited = window.update(cx, |s, _, _| s.run_menu == Some("merge-more") && !s.confirm_merge).unwrap_or(false);
    check("a failed fork's menu lists Merge…, disabled", merge_row.is_some() && waited);
    let _ = window.update(cx, |s, _, cx| {
        s.run_menu = None;
        cx.notify();
    });
    send(cx, Vec::new());
    // A fork whose last checks run coop recorded as a conflict, as a window opened later reads it:
    // the Checks tab is red with its first row failed, and Summary names no older failed check.
    let recorded = window
        .update(cx, |s, _, cx| {
            let shared = s.shared().clone();
            let last = serde_json::json!({"at": "2026-12-18T20:00:00Z", "kind": "review", "commit": "9ca2da24fd8a", "base": "4f1c2a",
                "state": "conflict", "conflict_files": ["src/calendar.rs", "README.md"], "list": [{"command": "./check", "state": "not_run"}]});
            let f = model::Fork { name: "conflict-run".into(), state: "idle".into(), last_checks: model::LastChecks::from_json(&last), ..Default::default() };
            shared.world.lock().unwrap_or_else(|e| e.into_inner()).projects.iter_mut().find(|p| p.name == "ledger")?.forks.push(f.clone());
            s.open_fork("ledger", "conflict-run", cx);
            s.tab = ui::Tab::Checks;
            Some(views::review::checks_at_rest(&f, "", "main"))
        })
        .ok()
        .flatten();
    send(cx, vec![]);
    let files_listed = drawn_at(any, cx, "conflict files").await.is_some();
    check("a recorded conflict lists the files coop says conflict", files_listed);
    snap(cx, "fork-checks-recorded-conflict");
    if let Ok(shared) = window.update(cx, |s, _, _| s.shared().clone()) {
        if let Some(p) = shared.world.lock().unwrap_or_else(|e| e.into_inner()).projects.iter_mut().find(|p| p.name == "ledger") {
            p.forks.retain(|f| f.name != "conflict-run");
        }
    }
    check(
        "a checks run coop recorded as a conflict reads as one in a window opened later",
        recorded.is_some_and(|(mark, rebase, says, failed)| {
            matches!(mark, crate::controls::Mark::Failed("The fork has a merge conflict"))
                && rebase == model::StepState::Failed
                && says.contains("conflicts with")
                && failed.is_none()
        }),
    );
    // A project branch whose update from the remote stopped on a conflict: its row lists the files
    // and offers the project's agent, whose conversation opens with the app's fixed request.
    let _ = window.update(cx, |s, _, cx| {
        s.go(Page::Review, cx);
        s.note_branch_conflict("atlas-api", vec!["src/quota.rs".into(), "README.md".into()], None);
        cx.notify();
    });
    send(cx, vec![]);
    let noted = drawn_at(any, cx, "branch conflict atlas-api").await.is_some();
    snap(cx, "branch-conflict");
    press_drawn(cx, "branch conflict button atlas-api").await;
    send(cx, vec![]);
    let asked = window
        .update(cx, |s, _, _| {
            let asked = s.branch_conflicts.get("atlas-api").is_some_and(|c| c.asked);
            let said = s.project_threads.get("atlas-api").is_some_and(|t| {
                t.items().iter().any(|i| matches!(i, crate::acp::Item::You(text) if text.contains("Rebase main onto origin/main") && !text.contains("quota.rs")))
            });
            asked && said && s.agent_open.as_deref() == Some("atlas-api")
        })
        .unwrap_or(false);
    snap(cx, "branch-conflict-asked");
    let cleared = window
        .update(cx, |s, _, cx| {
            s.updated("atlas-api");
            let cleared = !s.branch_conflicts.contains_key("atlas-api");
            s.switch_agent(None, cx);
            cleared
        })
        .unwrap_or(false);
    check(
        "a branch whose update stopped on a conflict lists the files, asks the project's agent with fixed words, and clears after an update",
        noted && asked && cleared,
    );
    // The branch menu of a project with no agent at work: list, switch, create and delete, each
    // simulated. A project whose loop runs lists its branches and switches none.
    let on_branch = |cx: &mut gpui::AsyncApp, project: &'static str| {
        window
            .update(cx, |s, _, _| {
                let world = s.shared().world.lock().unwrap_or_else(|e| e.into_inner());
                world.project(project).and_then(|p| p.branch.as_ref()).map(|b| b.name.clone())
            })
            .ok()
            .flatten()
            .unwrap_or_default()
    };
    let branch_names = |cx: &mut gpui::AsyncApp| window.update(cx, |s, _, _| s.branch_list.clone().map(|(_, list)| list)).ok().flatten().unwrap_or_default();
    let _ = window.update(cx, |s, _, cx| {
        s.toast = None;
        s.open_branch("dispatch", cx);
    });
    send(cx, vec![]);
    let was = on_branch(cx, "dispatch");
    press_drawn(cx, "branch name").await;
    send(cx, vec![]);
    let listed = branch_names(cx);
    let opened = window.update(cx, |s, _, _| s.run_menu == Some("branches")).unwrap_or(false) && listed.first() == Some(&was) && listed.len() == 3;
    snap(cx, "branch-menu");
    press_drawn(cx, "branch menu row release/2.4").await;
    send(cx, vec![]);
    let switched = on_branch(cx, "dispatch") == "release/2.4" && window.update(cx, |s, _, _| s.run_menu.is_none()).unwrap_or(false);
    // A name Git does not take leaves Create disabled; a good one creates the branch and switches.
    press_drawn(cx, "branch name").await;
    let _ = window.update(cx, |s, _, cx| s.branch_new.update(cx, |f, cx| f.set_text("-D", cx)));
    send(cx, vec![]);
    press_drawn(cx, "branch menu create").await;
    send(cx, vec![]);
    let refused = on_branch(cx, "dispatch") == "release/2.4";
    let _ = window.update(cx, |s, _, cx| s.branch_new.update(cx, |f, cx| f.set_text("feature/quota", cx)));
    send(cx, vec![]);
    press_drawn(cx, "branch menu create").await;
    send(cx, vec![]);
    let created = refused && on_branch(cx, "dispatch") == "feature/quota";
    // A branch whose commits are nowhere else asks first; one with none goes at once.
    press_drawn(cx, "branch name").await;
    send(cx, vec![]);
    press_drawn(cx, "branch menu delete spike-cache").await;
    send(cx, vec![]);
    let asked = window.update(cx, |s, _, _| s.branch_delete.as_ref().is_some_and(|a| a.branch == "spike-cache" && a.commits == 2)).unwrap_or(false);
    snap(cx, "branch-delete-ask");
    press_drawn(cx, "branch delete go").await;
    send(cx, vec![]);
    // Delete keeps the menu open for the next branch. Toggling it here
    // would hide the second button and wait for a row that cannot appear.
    let remaining = branch_names(cx);
    let deleted = asked && !remaining.iter().any(|b| b == "spike-cache") && remaining.iter().any(|b| b == "release/2.4");
    press_drawn(cx, "branch menu delete release/2.4").await;
    send(cx, vec![]);
    let at_once =
        window.update(cx, |s, _, _| s.branch_delete.is_none()).unwrap_or(false) && branch_names(cx) == [was.as_str(), "feature/quota"];
    // Back as it was, for the checks after this one.
    let _ = window.update(cx, |s, _, cx| {
        s.run_branch("dispatch", crate::git::BranchOp::Switch(was.clone()), cx);
        s.toast = None;
        s.open_branch("atlas-api", cx);
    });
    send(cx, vec![]);
    let held = window
        .update(cx, |s, _, _| {
            let world = s.shared().world.lock().unwrap_or_else(|e| e.into_inner());
            // Agents run in atlas-api, but none is writing an answer in its conversation: no switch waits.
            world.project("atlas-api").is_some_and(|p| s.branch_hold(&world, p, true).is_none() && s.branch_hold(&world, p, false).is_none())
        })
        .unwrap_or(false);
    check(
        "the branch menu lists the branches, switches, creates and deletes, asks before a branch with its own commits, and holds no switch for agents that are not writing an answer",
        opened && switched && created && deleted && at_once && held,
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
    let _ = window.update(cx, |shell, _, cx| {
        // The running demo finishes on a timer. A fast machine can get here before the menu changes.
        shell.demo.update(|w| {
            if w.project("dispatch").is_some_and(|p| p.forks.iter().any(|f| f.name == "leases" && f.running)) {
                demo::finish_fork(w, "dispatch", "leases", std::time::SystemTime::now());
            }
        });
        shell.open_fork("dispatch", "leases", cx);
    });
    send(cx, Vec::new());
    // A fork coop lists as ready was checked at its head: the row's "Ready to merge" and the
    // Checks tab then agree.
    check(
        "a fork that finished is ready at the commit its checks ran on",
        window
            .update(cx, |s, _, _| {
                let head = s.review.as_ref().and_then(|r| r.commits.first()).map(|c| c.0.clone()).unwrap_or_default();
                let w = s.shared().world.lock().unwrap_or_else(|e| e.into_inner());
                w.project("dispatch").and_then(|p| p.forks.iter().find(|f| f.name == "leases")).is_some_and(|f| {
                    f.standing() == "Ready to merge" && !head.is_empty() && f.last_checks.as_ref().is_some_and(|l| l.passed && l.commit == head)
                })
            })
            .unwrap_or(false),
    );
    press_drawn(cx, "merge-more arrow").await;
    check("the fork menu opens beside Run checks", window.update(cx, |s, _, _| s.run_menu == Some("merge-more")).unwrap_or(false));
    // The menu lists every fork action, whether it can run now or not; Discard follows the divider.
    let rows = ["fork menu checks", "fork menu editor", "fork menu discard"];
    for row in rows {
        let _ = crate::controls::take_place(row);
    }
    send(cx, Vec::new());
    let drawn: Vec<_> = rows.iter().map(|row| crate::controls::take_place(row)).collect();
    check("the fork menu lists Run checks, Open in editor and Discard fork", drawn.iter().all(Option::is_some));
    match drawn[2].map(|b| b.center()) {
        Some(at) => click(cx, f32::from(at.x), f32::from(at.y)),
        None => println!("      fork menu discard was not drawn"),
    }
    send(cx, Vec::new());
    snap(cx, "discard-confirm");
    check(
        "the discard question focuses Cancel, so Return keeps the fork",
        window.update(cx, |s, window, _| s.confirm_focus.is_focused(window)).unwrap_or(false),
    );
    let discard_go = drawn_box(any, cx, "discard go").await;
    let contrast = ring_contrast(cx, discard_go);
    check(&format!("the focus ring on a danger button stands apart from its fill ({contrast:.1}:1)"), contrast >= 3.);
    check("Discard asks before it deletes the fork", has_fork(cx) && window.update(cx, |s, _, _| s.confirm_discard).unwrap_or(false));
    let _ = window.update(cx, |shell, _, cx| shell.open_fork("dispatch", "leases", cx));
    check("opening a fork again drops the question", window.update(cx, |shell, _, _| !shell.confirm_discard).unwrap_or(false));
    // --land-test's press: a merge the window holds starts nothing and gives the window's reason at
    // once. The check makes leases conflict itself, and puts its state back after.
    for _ in 0..40 {
        if !window.update(cx, |s, _, _| s.op_running()).unwrap_or(false) {
            break;
        }
        cx.background_executor().timer(Duration::from_millis(250)).await;
    }
    // Sets leases's state and gives back the one it had.
    let leases = |shell: &Shell, state: String| {
        let mut was = String::new();
        shell.demo.update(|w| {
            if let Some(f) = w.projects.iter_mut().filter(|p| p.name == "dispatch").flat_map(|p| &mut p.forks).find(|f| f.name == "leases") {
                was = std::mem::replace(&mut f.state, state);
            }
        });
        was
    };
    let held = window
        .update(cx, |shell, _, cx| {
            let was = leases(shell, "conflict".into());
            shell.open_fork("dispatch", "leases", cx);
            let held = crate::probes::start_or_held(shell, model::OpKind::Merge, cx);
            leases(shell, was);
            (held, shell.op_running())
        })
        .unwrap_or_default();
    check(
        "a merge the window holds starts nothing and gives the window's reason",
        held.0.as_deref().is_some_and(|why| why.contains("conflicts with newer work")) && !held.1,
    );
    // A whole file is discarded from the keyboard alone: Tab from the file filter to the first
    // row's More button, Return opens the right click's menu, and its Discard asks first.
    let _ = window.update(cx, |shell, _, cx| {
        let op = {
            let world = shell.shared().world.lock().unwrap_or_else(|e| e.into_inner());
            demo::refused_merge(&world, "dispatch", "leases", model::MERGE_CHECKOUT_CHANGED)
        };
        shell.check_runs.insert((true, "dispatch".into(), "leases".into()), std::sync::Arc::new(op));
        shell.open_checkout("dispatch", cx);
    });
    let paths = |cx: &mut gpui::AsyncApp| window.update(cx, |s, _, _| s.checkout.as_ref().map(|r| r.paths())).ok().flatten().unwrap_or_default();
    let listed = draw_until(any, cx, "the simulated uncommitted files", |cx| paths(cx).len() == 3).await;
    let _ = window.update(cx, |shell, window, cx| {
        if let Some(r) = &shell.checkout {
            window.focus(&gpui::Focusable::focus_handle(r.filter().read(cx), cx), cx);
        }
    });
    send(cx, vec![]);
    // The filter, then the first row's staging box, the row itself and its More button.
    for stroke in ["tab", "tab", "tab", "enter"] {
        key(cx, stroke);
    }
    let menu = window.update(cx, |s, _, _| s.run_menu == Some("checkout-file-menu")).unwrap_or(false);
    // Stage File, then Discard Changes…, which asks in the shared card with Cancel focused.
    let asking = |cx: &mut gpui::AsyncApp| window.update(cx, |s, _, _| s.asking_file_discard()).unwrap_or(false);
    let cancel_focused = |cx: &mut gpui::AsyncApp| window.update(cx, |s, window, _| s.confirm_focus.is_focused(window)).unwrap_or(false);
    for stroke in ["tab", "tab", "enter"] {
        key(cx, stroke);
    }
    send(cx, vec![]);
    check("the file discard question focuses Cancel", asking(cx) && cancel_focused(cx));
    // Return on Cancel keeps the file and closes the question.
    key(cx, "enter");
    send(cx, vec![]);
    check("Return in the file discard question keeps the file", !asking(cx) && paths(cx).len() == 3);
    // Focus is back on the row's More button: Return opens the menu again, it asks again, and
    // Tab from Cancel reaches Discard, which removes the file.
    key(cx, "enter");
    for stroke in ["tab", "tab", "enter"] {
        key(cx, stroke);
    }
    send(cx, vec![]);
    let asked_again = asking(cx) && cancel_focused(cx);
    // Discard destroys: Return just after Tab reached it discards nothing; after a rest it does.
    for stroke in ["tab", "enter"] {
        key(cx, stroke);
    }
    send(cx, vec![]);
    check("Return just after Tab reached Discard discards nothing", asking(cx) && paths(cx).len() == 3);
    let _ = window.update(cx, |s, _, _| s.rest());
    key(cx, "enter");
    let gone = draw_until(any, cx, "the discarded file leaving the list", |cx| paths(cx).len() == 2).await;
    // Control-Return is the right click by key: the menu of the file the diff shows opens at its
    // row with the keyboard inside, and Escape closes it.
    let _ = window.update(cx, |_, window, cx| window.blur(cx));
    send(cx, vec![]);
    key(cx, "ctrl-enter");
    send(cx, vec![]);
    send(cx, vec![]);
    let by_key = window
        .update(cx, |s, window, cx| s.run_menu == Some("checkout-file-menu") && ui::trap_focus(ui::Trap::Menu).is_some_and(|inside| inside.contains_focused(window, cx)))
        .unwrap_or(false);
    key(cx, "escape");
    send(cx, vec![]);
    check("Control-Return opens the row's menu with the keyboard inside, and Escape closes it", by_key && window.update(cx, |s, _, _| s.run_menu.is_none()).unwrap_or(false));
    check(
        "a whole file is discarded from the keyboard: More, the file menu, Discard and its confirm",
        listed && menu && asked_again && gone && !paths(cx).contains(&"src/quota.rs".to_string()),
    );
    // A hunk's Stage sits on its header row, clear of the code: one press stages it, a second
    // press on the same spot leaves it out again.
    let picked = |cx: &mut gpui::AsyncApp| window.update(cx, |s, _, _| s.checkout.as_ref().map(|r| r.picked())).ok().flatten();
    let mut presses = Vec::new();
    for _ in 0..2 {
        let _ = crate::controls::take_place("checkout hunk 0:0");
        send(cx, vec![]);
        match crate::controls::take_place("checkout hunk 0:0") {
            // Stage is the bar's first button, 68 points wide after the bar's 2-point padding.
            Some(bar) => click(cx, f32::from(bar.left()) + 36., f32::from(bar.center().y)),
            None => println!("      the first hunk's bar was not drawn"),
        }
        send(cx, vec![]);
        presses.push(picked(cx));
    }
    check("a hunk's Stage on its header row stages the hunk, and a second press leaves it out", presses == [Some(1), Some(0)]);
    // Tab stops on a button that cannot be pressed, and the window shows its reason under it.
    let _ = window.update(cx, |shell, window, cx| {
        if let Some(r) = &shell.checkout {
            window.focus(&gpui::Focusable::focus_handle(r.message().read(cx), cx), cx);
        }
    });
    send(cx, vec![]);
    let message_frame = |cx: &mut gpui::AsyncApp| {
        window.update(cx, |shell, _, _| shell.checkout.as_ref().and_then(|r| input::drawn_lit(r.message()))).ok().flatten()
    };
    let lit_before = message_frame(cx);
    key(cx, "tab");
    // `send` draws before the moved focus is applied; the window draws once after it.
    let _ = cx.update_window(any, |_, window, cx| window.draw(cx).clear(cx));
    let lit_after = message_frame(cx);
    let why = cx.update_window(any, |_, window, _| crate::controls::focused_why(window)).ok().flatten();
    let card = crate::controls::take_place("focused why");
    check(
        "Tab reaches a disabled button and shows why it cannot be pressed, under it",
        why.as_ref().map(|(why, _)| why.as_ref()) == Some("Stage a file or a hunk first.")
            && why.zip(card).is_some_and(|((_, at), card)| card.top() >= at.bottom()),
    );
    // The frame is drawn before the field inside it: the frame Tab left is unlit in the very next frame.
    check(
        "the commit message's frame goes dark in the same frame Tab leaves it",
        lit_before == Some(true) && lit_after == Some(false),
    );
    let _ = window.update(cx, |shell, _, cx| {
        shell.leave_checkout(cx);
        shell.check_runs.remove(&(true, "dispatch".into(), "leases".into()));
        shell.open_fork("dispatch", "leases", cx);
    });
    send(cx, vec![]);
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
    let returned = window.update(cx, |shell, _, cx| {
        shell.open_checkout("dispatch", cx);
        for _ in 0..6 {
            shell.tick_checkout_return(false, cx);
        }
        shell.run_menu = Some("test");
        for _ in 0..6 {
            shell.tick_checkout_return(true, cx);
        }
        shell.run_menu = None;
        for _ in 0..4 {
            shell.tick_checkout_return(true, cx);
        }
        let stayed = shell.standalone_checkout().is_some();
        shell.tick_checkout_return(true, cx);
        stayed && shell.standalone_checkout().is_none()
    });
    check("a clean checkout counts only visible seconds before returning", returned.unwrap_or(false));
    // Stay is a button beside the countdown, and pressing it stops the return.
    let _ = window.update(cx, |shell, _, cx| shell.open_checkout("dispatch", cx));
    let pressed = press_drawn(cx, "checkout stay").await;
    let kept = window.update(cx, |shell, _, cx| {
        for _ in 0..8 {
            shell.tick_checkout_return(true, cx);
        }
        shell.standalone_checkout().is_some()
    });
    check("Stay beside the countdown keeps the clean checkout open", pressed && kept.unwrap_or(false));
    let _ = window.update(cx, |shell, _, cx| shell.leave_checkout(cx));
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
        // The way back is a button as wide as its label at the page's left, not a bar across it.
        let back = drawn_box(any, cx, "commit back").await;
        check("the way back to the branch is a small button at the left", back.is_some_and(|b| b.size.width < px(300.) && b.left() < px(800.)));
        let _ = window.update(cx, |shell, _, cx| shell.open_branch("dispatch", cx));
        send(cx, Vec::new());
    }
    // A commit's Task link is a Tab stop, and Return on it opens the task, as a click does.
    {
        let closed = window
            .update(cx, |shell, _, _| {
                let w = shell.shared().world.lock().unwrap_or_else(|e| e.into_inner());
                w.shipped
                    .iter()
                    .find(|c| w.project(&c.project).is_some_and(|p| p.find_task(&c.task).is_some()))
                    .map(|c| (c.project.clone(), c.sha.clone(), c.task.clone()))
            })
            .ok()
            .flatten();
        let opened = match &closed {
            Some((project, sha, task)) => {
                let _ = window.update(cx, |shell, window, cx| {
                    shell.open_commit(project, sha, cx);
                    window.blur(cx);
                });
                send(cx, Vec::new());
                let reached = tab_to(cx, "tab", "CommitTask");
                key(cx, "enter");
                reached && window.update(cx, |shell, _, _| shell.task.as_ref().is_some_and(|(_, id)| id == task)).unwrap_or(false)
            }
            None => false,
        };
        check("Tab reaches a commit's Task link and Return opens the task", opened);
        let _ = window.update(cx, |shell, _, cx| {
            shell.close_task(cx);
            shell.open_branch("dispatch", cx);
        });
        send(cx, Vec::new());
    }
    let pressed = press_drawn(cx, "branch open in editor").await;
    let simulated = window
        .update(cx, |s, _, _| {
            let notices = [&s.toast, &s.toast_next].map(|t| t.as_ref().map(|t| t.text.as_ref()));
            let said = notices.into_iter().flatten().any(|text| text.starts_with("Simulated data. On this Mac this opens dispatch in "));
            if !said {
                println!("      editor notices: {notices:?}");
            }
            said
        })
        .unwrap_or(false);
    check("a clean demo branch shows Open in editor and simulates the action", pressed && simulated);
    // While an update from the remote runs, the push menu still lists Sign and push, disabled like
    // Sign: a press leaves the menu open and starts nothing.
    let _ = window.update(cx, |s, _, cx| {
        s.pulling.push("dispatch".into());
        s.open_branch("dispatch", cx);
        s.toggle_run_menu("push", "", cx);
    });
    let sign_push = drawn_at(any, cx, "branch menu sign and push").await;
    if let Some(at) = sign_push {
        click(cx, f32::from(at.x), f32::from(at.y));
    }
    let waited = window.update(cx, |s, _, _| s.run_menu == Some("push") && s.confirm_push.is_none()).unwrap_or(false);
    check("with an update from the remote running, the push menu lists Sign and push, disabled", sign_push.is_some() && waited);
    let _ = window.update(cx, |s, _, cx| {
        s.pulling.retain(|p| p != "dispatch");
        s.run_menu = None;
        cx.notify();
    });
    send(cx, Vec::new());
    let unsigned_before = ahead(cx, "dispatch").1;
    press_drawn(cx, "branch sign").await;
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
    // A push the remote refused for its new commits makes Update from the remote the main
    // button, and once that update ends Push is the main button again.
    let _ = window.update(cx, |shell, _, cx| {
        shell.stage_push_failed("atlas-api", false, cx);
        shell.open_branch("atlas-api", cx);
    });
    let pressed = std::time::Instant::now();
    let offered = press_drawn(cx, "branch update").await;
    let updating = window.update(cx, |shell, _, _| shell.pulling.iter().any(|n| n == "atlas-api")).unwrap_or(false);
    let ended = draw_until(any, cx, "the simulated update from the remote", |cx| {
        window.update(cx, |shell, _, _| !shell.pulling.iter().any(|n| n == "atlas-api")).unwrap_or(false)
    })
    .await;
    if !ended {
        // Only to name the cause: whether the update ends late or never. The check still fails.
        let late = draw_until(any, cx, "the simulated update from the remote, late", |cx| {
            window.update(cx, |shell, _, _| !shell.pulling.iter().any(|n| n == "atlas-api")).unwrap_or(false)
        })
        .await;
        let toast = window.update(cx, |shell, _, _| (shell.pulling.clone(), shell.toast.as_ref().map(|t| t.text.clone()))).ok();
        println!("      pressed {:.1} s ago, ended late {late}, pulling and toast {toast:?}", pressed.elapsed().as_secs_f32());
    }
    let cleared = window.update(cx, |shell, _, _| shell.op.as_ref().is_some_and(|op| op.state.lock().is_ok_and(|s| s.push_failure.is_none()))).unwrap_or(false);
    let _ = crate::controls::take_place("branch update");
    send(cx, Vec::new());
    let back = crate::controls::take_place("branch update").is_none();
    check(
        "a push refused for new remote commits offers Update from the remote, and Push is back after it",
        offered && updating && ended && cleared && back,
    );
    let _ = window.update(cx, |shell, _, cx| shell.close_consoles(cx));
    // A push that failed because Git needed a password offers a terminal, and only it does.
    let _ = window.update(cx, |shell, _, cx| shell.stage_push_failed("dispatch", true, cx));
    // Pressed once the failure has settled, as a person sees it: its toast is up and the page
    // has drawn the reason, which places the button.
    let settled = draw_until(any, cx, "the failed push to settle", |cx| window.update(cx, |s, _, _| s.op_settled()).unwrap_or(false)).await;
    let _ = crate::controls::take_place("branch push in a terminal");
    send(cx, Vec::new());
    let offered = settled && press_drawn(cx, "branch push in a terminal").await;
    // A failure's toast still on screen holds the simulated run's line back until it goes.
    let ran = window
        .update(cx, |s, _, _| [&s.toast, &s.toast_next].into_iter().flatten().any(|t| t.text.contains("git push")))
        .unwrap_or(false);
    check("a push that needs a password offers Push in a terminal, which runs git push", offered && ran);
    let _ = window.update(cx, |shell, _, cx| shell.close_consoles(cx));
    // Push in the branch's menu runs the push the Push button runs, in the app.
    let _ = window.update(cx, |shell, _, cx| {
        shell.open_branch("atlas-api", cx);
        shell.toggle_run_menu("push", "", cx);
    });
    let pressed = press_drawn(cx, "branch menu push").await;
    let started = window
        .update(cx, |s, _, _| s.op.as_ref().is_some_and(|op| op.kind == model::OpKind::Push && op.projects == ["atlas-api"]))
        .unwrap_or(false);
    let pushed = wait_op(cx).await == Some(0);
    check("Push in the branch's menu pushes in the app with no terminal", pressed && started && pushed && quiet_push(cx));
    // A branch that follows no remote branch is published from the app, to its one remote, and
    // then follows it.
    let _ = window.update(cx, |shell, _, cx| {
        shell.demo.update(|w| demo::new_branch(w, "ledger", ""));
        shell.open_branch("ledger", cx);
    });
    let published = press_drawn(cx, "branch push").await && wait_op(cx).await == Some(0);
    let follows = window
        .update(cx, |s, _, _| {
            let w = s.shared().world.lock().unwrap_or_else(|e| e.into_inner());
            w.project("ledger").and_then(|p| p.branch.as_ref()).is_some_and(|b| b.upstream == format!("origin/{}", b.name))
        })
        .unwrap_or(false);
    check("Push publishes a new branch from the app, which then follows its remote", published && follows && quiet_push(cx));
    // In a submodule the branch is pushed, its config is left alone, and the notice says so with
    // the command that sets it, ready to copy.
    let _ = window.update(cx, |shell, _, cx| shell.stage_published_submodule("ledger", cx));
    let pushed = wait_op(cx).await == Some(0);
    let (unset, offered) = window
        .update(cx, |s, _, _| {
            let w = s.shared().world.lock().unwrap_or_else(|e| e.into_inner());
            let branch = w.project("ledger").and_then(|p| p.branch.as_ref()).filter(|b| b.upstream.is_empty()).map(|b| b.name.clone());
            let offered = [&s.toast, &s.toast_next].into_iter().flatten().find_map(|t| match &t.open {
                Some(crate::ui::Made::UpstreamCommand { remote, branch: b }) if t.text.contains(model::UPSTREAM_SUBMODULE) && Some(b) == branch.as_ref() => {
                    Some((remote.clone(), b.clone()))
                }
                _ => None,
            });
            (branch.is_some(), offered)
        })
        .unwrap_or((false, None));
    // Copy the command puts exactly the push that sets it on the clipboard.
    let copied = match &offered {
        Some((remote, branch)) => {
            let want = format!("git push -u origin refs/heads/{branch}:refs/heads/{branch}");
            // The Mac has one clipboard: another run of these tests can clear it between the copy
            // and the read, so a lost copy is made again.
            let held = cx.update(|cx| cx.read_from_clipboard());
            let copied = (0..5).any(|_| {
                let _ = window.update(cx, |s, _, cx| s.copy_upstream_command(remote, branch, cx));
                cx.update(|cx| cx.read_from_clipboard()).and_then(|c| c.text()).as_deref() == Some(want.as_str())
            });
            if let Some(held) = held {
                cx.update(|cx| cx.write_to_clipboard(held));
            }
            remote == "origin" && copied
        }
        None => false,
    };
    if !(pushed && unset && copied) {
        println!("      pushed {pushed}, unset {unset}, offered {offered:?}, copied {copied}");
    }
    check("Push in a submodule publishes the branch and offers to copy the command that makes it follow its remote", pushed && unset && copied);
    let _ = window.update(cx, |s, _, cx| {
        s.toast = None;
        s.toast_next = None;
        cx.notify();
    });
    let _ = window.update(cx, |shell, _, cx| shell.ask_push(vec!["atlas-api".to_string(), "dispatch".to_string()], true, cx));
    // Two branches wait for the card that names them; its button starts the push.
    let asked = window.update(cx, |shell, _, _| shell.confirm_push.as_ref().is_some_and(|(p, _)| p.len() == 2) && !shell.op_running()).unwrap_or(false);
    check("Push all with two branches asks first and pushes nothing yet", asked);
    // Held still from the press to the read: the simulation's loops commit to these branches again.
    hold(cx, true);
    let _ = window.update(cx, |shell, _, cx| shell.start_op(model::OpKind::Push, cx));
    let quiet_start = quiet_push(cx);
    let pushed_all = wait_op(cx).await == Some(0);
    check("Push all stays quiet while running and on success", quiet_start && quiet_push(cx));
    check("Push all pushes every branch that is left", pushed_all && ahead(cx, "atlas-api").0 == 0 && ahead(cx, "dispatch").0 == 0);
    hold(cx, false);
    let _ = window.update(cx, |shell, _, cx| shell.close_consoles(cx));
    send(cx, Vec::new());

    // Answer a decision: open the blocked task, type, press enter.
    let blocked = |cx: &mut gpui::AsyncApp| {
        window
            .update(cx, |shell, _, _| shell.shared().world.lock().map(|w| w.needs.iter().filter(|n| n.task.is_some()).count()).unwrap_or(0))
            .unwrap_or(0)
    };
    let before_answer = blocked(cx);
    // A Todo task's empty message box ends its panel at the window's bottom edge: Tab's reason for
    // its disabled send button shows above it, never over it or outside the window. (A blocked
    // task's Send answer has the switch to its agent under it, so it is not at the edge.)
    let _ = window.update(cx, |shell, _, cx| {
        let todo = shell.shared().world.lock().ok().and_then(|w| {
            w.projects.iter().find_map(|p| p.tasks.iter().find(|t| t.state == model::TaskState::Todo && !t.more.backlog).map(|t| (p.name.clone(), t.id.clone())))
        });
        if let Some((project, id)) = todo {
            shell.open_task(&project, &id, cx);
        }
    });
    send(cx, Vec::new());
    let _ = window.update(cx, |shell, window, cx| {
        shell.thread_input.update(cx, |i, cx| i.set_text("", cx));
        window.focus(&gpui::Focusable::focus_handle(shell.thread_input.read(cx), cx), cx);
    });
    send(cx, Vec::new());
    let _ = crate::controls::take_place("focused why");
    // The first Tab stop after the field is its Attach files button, the second the send button.
    key(cx, "tab");
    key(cx, "tab");
    let _ = cx.update_window(any, |_, window, cx| window.draw(cx).clear(cx));
    let (why, room) = cx
        .update_window(any, |_, window, _| (crate::controls::focused_why(window), window.viewport_size().height))
        .unwrap_or((None, px(0.)));
    let card = crate::controls::take_place("focused why");
    check(
        "Tab's reason for a disabled button at the bottom edge shows above it, inside the window",
        why.zip(card).is_some_and(|((_, at), card)| {
            at.bottom() + card.size.height > room && card.bottom() <= at.top() && card.top() >= px(0.)
        }),
    );
    let _ = window.update(cx, |shell, _, cx| shell.open_first_blocked(cx));
    send(cx, Vec::new());
    let _ = window.update(cx, |shell, window, cx| window.focus(&gpui::Focusable::focus_handle(shell.answer_input.read(cx), cx), cx));
    send(cx, Vec::new());
    // The question's own field answers it and the box at the panel's foot writes to the agent:
    // both are drawn at once, and a typed key lands in the one that has the keyboard.
    let type_x = |cx: &mut gpui::AsyncApp| {
        let _ = cx.update_window(any, |_, window, cx| {
            window.dispatch_keystroke(Keystroke { modifiers: Modifiers::default(), key: "x".into(), key_char: Some("x".into()) }, cx);
        });
        send(cx, vec![]);
    };
    type_x(cx);
    let typed_answer = window.update(cx, |shell, _, cx| shell.answer_input.read(cx).text() == "x" && shell.thread_input.read(cx).text().is_empty()).unwrap_or(false);
    let _ = window.update(cx, |shell, window, cx| window.focus(&gpui::Focusable::focus_handle(shell.thread_input.read(cx), cx), cx));
    send(cx, Vec::new());
    type_x(cx);
    let to_agent = window.update(cx, |shell, _, cx| shell.thread_input.read(cx).text() == "x" && shell.answer_input.read(cx).text() == "x").unwrap_or(false);
    let both = window.update(cx, |shell, _, cx| shell.answer_input.read(cx).drawn().is_some() && shell.thread_input.read(cx).drawn().is_some()).unwrap_or(false);
    let _ = window.update(cx, |shell, _, cx| shell.thread_input.update(cx, |i, cx| i.set_text("", cx)));
    check(
        "a blocked task's question has its own answer field, and the box at the foot writes to the agent",
        typed_answer && to_agent && both,
    );
    if !(typed_answer && to_agent && both) {
        println!("      answered {typed_answer:?}, to the agent {to_agent:?}, both drawn {both:?}");
    }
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
    // An option is chosen, not typed: the field stays for words of the person's own, a second
    // press clears the choice, and what goes is the option's whole text.
    let _ = window.update(cx, |shell, window, cx| {
        shell.answer_input.update(cx, |i, cx| i.set_text("", cx));
        let offered = shell.open_choices();
        shell.choose_option(&offered.options[1], window, cx);
        shell.choose_option(&offered.options[1], window, cx);
        shell.choose_option(&offered.options[0], window, cx);
    });
    send(cx, Vec::new());
    let (field, answer, chosen) = window
        .update(cx, |shell, _, cx| (shell.answer_input.read(cx).text(), shell.answer_text(cx), shell.chosen_option().map(str::to_string)))
        .unwrap_or_default();
    check(
        "pressing an option that has no letter chooses it, one at a time, and its whole text is the answer",
        field.is_empty() && answer == "Yes, drop the button: a lost key is replaced." && chosen.as_deref() == Some(answer.as_str()),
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
    key(cx, "ctrl-1");
    check("Option-Command-1 opens Overview", state(cx).0 == Page::Overview);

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
    // The chart is one Tab stop: Left goes to its newest mark and shows the same card.
    let _ = window.update(cx, |shell, window, cx| {
        shell.chart_key.set(None);
        window.focus(&shell.chart_focus.clone(), cx);
        cx.notify();
    });
    send(cx, vec![]);
    key(cx, "left");
    send(cx, vec![]);
    let by_key = window.update(cx, |shell, _, _| shell.chart_key.get().is_some() && shell.hovered_blocks.get() > 0).unwrap_or(false);
    snap(cx, "chart-key");
    check("Left on the throughput chart goes to a mark and shows what was blocked", by_key);
    // A moment something was used is a mark too, with a card that names each server and secret.
    let _ = window.update(cx, |shell, _, cx| {
        shell.set_scope(None, None, cx);
        shell.chart_key.set(None);
        shell.mark_uses_now();
        cx.notify();
    });
    send(cx, vec![]);
    let on_use = |cx: &mut gpui::AsyncApp| {
        window
            .update(cx, |shell, _, _| shell.chart_key.get().is_some_and(|t| shell.use_marks.iter().any(|m| m.t == t)) && shell.hovered_blocks.get() == 0)
            .unwrap_or(false)
    };
    let _ = window.update(cx, |shell, window, cx| window.focus(&shell.chart_focus.clone(), cx));
    for _ in 0..12 {
        if on_use(cx) {
            break;
        }
        key(cx, "left");
        send(cx, vec![]);
    }
    let used = on_use(cx);
    snap(cx, "chart-use");
    check("Left on the throughput chart goes to an SSH sign-in and an MCP request too", used);
    // The drawer's top edge is a Tab stop: Down makes the drawer shorter, Return resets it.
    let _ = window.update(cx, |shell, window, cx| {
        shell.chart_key.set(None);
        shell.ask_agent(cx);
        window.focus(&shell.grip_focus.clone(), cx);
        cx.notify();
    });
    send(cx, vec![]);
    let _ = window.update(cx, |shell, window, cx| {
        window.focus(&shell.grip_focus.clone(), cx);
        cx.notify();
    });
    send(cx, vec![]);
    let tall = window.update(cx, |shell, _, _| shell.dock_h).unwrap_or(0.);
    key(cx, "down");
    let short = window.update(cx, |shell, _, _| shell.dock_h).unwrap_or(0.);
    key(cx, "enter");
    let reset = window.update(cx, |shell, _, _| shell.dock_h).unwrap_or(0.);
    let _ = window.update(cx, |shell, window, cx| {
        shell.agent_open = None;
        window.blur(cx);
        cx.notify();
    });
    send(cx, vec![]);
    check("Down on the drawer's top edge makes the drawer shorter and Return resets it", short < tall && reset == tall);
    // The viewer by keys: Return puts a comment box, an arrow moves it, Shift with an arrow sizes
    // it, and `]` moves the divider of a comparison in one pane.
    let _ = window.update(cx, |shell, window, cx| {
        shell.open_lightbox(vec!["/x/after-login.png".into(), "/x/before-login.png".into()], 0, cx);
        if let Some(view) = shell.lightbox.as_mut() {
            view.about = Some((false, "orbit-web".into(), "t".into()));
        }
        // The keyboard is where a click on a picture leaves it: on something of the window.
        window.focus(&shell.rail_focus.clone(), cx);
        cx.notify();
    });
    send(cx, vec![]);
    key(cx, "enter");
    let put = window.update(cx, |shell, _, _| shell.lightbox.as_ref().and_then(|v| v.mark.filter(|_| v.box_keyed()))).ok().flatten();
    key(cx, "right");
    let moved = window.update(cx, |shell, _, _| shell.lightbox.as_ref().and_then(|v| v.mark)).ok().flatten();
    key(cx, "shift-down");
    let sized = window.update(cx, |shell, _, _| shell.lightbox.as_ref().and_then(|v| v.mark)).ok().flatten();
    let _ = window.update(cx, |shell, _, cx| {
        shell.lightbox_compare(cx);
        shell.lightbox_swipe(true, cx);
    });
    send(cx, vec![]);
    let was = window.update(cx, |shell, _, _| shell.lightbox.as_ref().map(|v| v.split)).ok().flatten();
    key(cx, "]");
    let now_at = window.update(cx, |shell, _, _| shell.lightbox.as_ref().map(|v| v.split)).ok().flatten();
    let _ = window.update(cx, |shell, _, cx| {
        shell.shot_input.update(cx, |i, cx| i.set_text("", cx));
        shell.close_lightbox(cx);
    });
    send(cx, vec![]);
    check(
        "in the viewer Return puts a comment box, Right moves it, Shift-Down sizes it and ] moves the divider",
        matches!((put, moved, sized), (Some(a), Some(b), Some(c)) if b.0 > a.0 && b.2 > a.2 && c.3 > b.3 && c.1 == b.1) && matches!((was, now_at), (Some(a), Some(b)) if b > a),
    );

    // A blocked host on the map opens why it was blocked, and the rule, beside the Network page.
    // A blocked try waits for nobody, so Needs you lists none.
    let before = cx.update(|cx| cx.read_from_clipboard());
    let _ = window.update(cx, |shell, _, cx| shell.open_blocked("orbit-web", "registry.yarnpkg.com", None, cx));
    let opened = window
        .update(cx, |shell, _, _| {
            let said = shell.blocked_info.as_ref().is_some_and(|(_, _, b)| b.fix.is_some() && !b.how.is_empty());
            (shell.page, shell.blocked.clone(), said && shell.blocked_fork.is_none())
        })
        .ok();
    check(
        "a blocked host opens the host and its rule beside the Network page",
        opened
            .is_some_and(|(page, open, fix)| page == Page::Network && open.is_some_and(|(_, host)| host == "registry.yarnpkg.com") && fix),
    );
    // Its one Allow button adds the rule and opens the approval: nothing is allowed without it.
    let allowed = window
        .update(cx, |shell, _, cx| {
            shell.add_blocked_rule(cx);
            (shell.blocked.is_none(), shell.approval.clone())
        })
        .ok();
    check(
        "Allow on a blocked host opens the project's approval, not an allowed host",
        allowed.is_some_and(|(closed, approval)| closed && approval.as_deref() == Some("orbit-web")),
    );
    let _ = window.update(cx, |shell, _, cx| {
        shell.close_blocked(cx);
        shell.close_approval(cx);
        shell.open_needs.clear();
    });
    // An attempt to an address: coop's TCP rule on the recorded port, in coop's words. The typed
    // port is the only thing a person changes, and Allow waits for a port coop has previewed.
    let press_named = |cx: &mut gpui::AsyncApp, name: &str| {
        send(cx, vec![]);
        let at = window.update(cx, |s, _, _| s.scroll(name).handle.bounds()).ok().filter(|b| b.size.width > px(0.));
        if let Some(b) = at {
            click(cx, f32::from(b.center().x), f32::from(b.center().y));
        }
        send(cx, vec![]);
        at.is_some()
    };
    let rule = |cx: &mut gpui::AsyncApp| {
        window
            .update(cx, |s, _, _| s.blocked_info.as_ref().and_then(|(_, _, b)| b.edit.as_ref()).map(|e| (e.yaml.clone(), e.added.as_ref().map(|a| a.words()))))
            .ok()
            .flatten()
    };
    let _ = window.update(cx, |shell, _, cx| shell.open_blocked("orbit-web", "93.184.216.34", None, cx));
    let filled = window.update(cx, |s, _, cx| s.blocked_port.read(cx).text()).unwrap_or_default();
    check(
        "an address attempt opens with coop's TCP rule and its port in the field",
        filled == "5432" && rule(cx).is_some_and(|(_, words)| words.as_deref() == Some("TCP to 93.184.216.34 on port 5432")),
    );
    let _ = window.update(cx, |s, _, cx| s.blocked_port.update(cx, |f, cx| f.set_text("5432, 22", cx)));
    let unpreviewed = rule(cx).is_none();
    press_named(cx, "blocked-save");
    let refused = unpreviewed && window.update(cx, |s, _, _| s.blocked.is_some() && s.approval.is_none()).unwrap_or(false);
    check("a port that is not one number from 1 to 65535 leaves Allow disabled and adds nothing", refused);
    let _ = window.update(cx, |s, _, cx| s.blocked_port.update(cx, |f, cx| f.set_text("6543", cx)));
    let changed = rule(cx).is_some_and(|(yaml, words)| {
        yaml == "  - to: {cidr: \"93.184.216.34/32\"}\n    protocol: tcp\n    ports: [6543]\n" && words.as_deref() == Some("TCP to 93.184.216.34 on port 6543")
    });
    check("a typed port is previewed again and only the port changes", changed);
    let opened = press_named(cx, "blocked-save") && window.update(cx, |s, _, _| s.blocked.is_none() && s.approval.as_deref() == Some("orbit-web")).unwrap_or(false);
    check("Allow on the address rule opens the approval and approves nothing", opened);
    // Decline takes the review's new rules out of the project file again, and the panel then reads
    // the settings as they are, with nothing waiting.
    let _ = window.update(cx, |s, _, cx| s.answer_approval(false, cx));
    send(cx, vec![]);
    send(cx, vec![]);
    snap(cx, "declined-added-rule");
    let reopened = window.update(cx, |s, _, _| s.declined.is_none() && s.approve.as_ref().is_some_and(|a| !a.declined())).unwrap_or(false);
    check("Decline removes the new rules and the panel shows the settings again", reopened);
    // A request the file already covers with a wider planted range names every covering rule.
    let _ = window.update(cx, |shell, _, cx| {
        shell.close_approval(cx);
        shell.open_blocked("orbit-web", "100.1.1.1", None, cx);
    });
    let covered = window
        .update(cx, |s, _, _| s.blocked_info.as_ref().and_then(|(_, _, b)| b.edit.as_ref()).map(|e| (e.digest.is_empty(), e.covered_by.len())))
        .ok()
        .flatten();
    check("a request a planted range covers adds nothing and names both covering rules", covered == Some((true, 2)));
    // A host tried on several ports: coop's draft lists them all, so the field starts empty, nothing
    // is previewed and Allow does nothing until one port is typed; then only that port is asked for.
    let several = crate::ui::blocked::DEMO_TRIED_SEVERAL;
    let _ = window.update(cx, |shell, _, cx| shell.open_blocked("orbit-web", several, None, cx));
    let empty = window.update(cx, |s, _, cx| s.blocked_port.read(cx).text().is_empty()).unwrap_or(false) && rule(cx).is_none();
    press_named(cx, "blocked-save");
    let waited = empty && window.update(cx, |s, _, _| s.blocked.is_some() && s.approval.is_none()).unwrap_or(false);
    check("a host tried on several ports opens with an empty port field and Allow waits for one", waited);
    let _ = window.update(cx, |s, _, cx| s.blocked_port.update(cx, |f, cx| f.set_text("80", cx)));
    let one = rule(cx).is_some_and(|(yaml, words)| {
        yaml == format!("  - to: {{cidr: \"{several}/32\"}}\n    protocol: tcp\n    ports: [80]\n") && words == Some(format!("TCP to {several} on port 80"))
    });
    check("a port typed for a host tried on several ports asks for that port alone", one);
    let _ = window.update(cx, |shell, _, cx| shell.close_blocked(cx));
    // Create rule… on Blocked activity opens the panel beside the list: the page, its filter and
    // the sidebar's All projects stay, and closing the panel shows the list again.
    let kept = window
        .update(cx, |shell, _, cx| {
            shell.scope = Default::default();
            shell.open_activity(true, false, cx);
            shell.open_blocked("orbit-web", "registry.yarnpkg.com", None, cx);
            let beside = shell.showing_activity() && shell.scope.project.is_none() && shell.blocked.is_some();
            shell.close_blocked(cx);
            (beside, shell.showing_activity())
        })
        .ok();
    check("Create rule… opens the blocked panel beside Blocked activity and keeps it", kept == Some((true, true)));
    let _ = window.update(cx, |shell, _, cx| {
        shell.clear_network_panel();
        cx.notify();
    });

    // Sign in on a Needs-you row and on a signed-out account's card opens the app's own
    // sign-in tab, never a terminal outside the app.
    let sign_in_tab = |cx: &mut gpui::AsyncApp| {
        window
            .update(cx, |shell, _, _| {
                let open = shell.consoles.iter().any(|c| c.label == "Sign in · Codex" && c.title == "coop login codex@personal");
                open && shell.console.as_ref().is_some_and(|c| c.label == "Sign in · Codex")
            })
            .unwrap_or(false)
    };
    let _ = window.update(cx, |shell, _, cx| {
        shell.close_consoles(cx);
        shell.set_scope(None, None, cx);
        shell.needs_kind = None;
        shell.go(Page::Needs, cx);
        shell.scroll("needs").handle.set_offset(point(px(0.), px(0.)));
    });
    send(cx, Vec::new());
    let signed_out = window
        .update(cx, |shell, _, _| {
            shell.shared().world.lock().ok().and_then(|w| w.needs.iter().find(|n| n.title.contains("codex@personal")).map(|n| n.title.clone()))
        })
        .ok()
        .flatten()
        .unwrap_or_default();
    press_drawn(cx, &format!("need act {signed_out}")).await;
    snap(cx, "needs-sign-in");
    check("Sign in on a Needs-you row opens the app's sign-in tab", sign_in_tab(cx));
    let _ = window.update(cx, |shell, _, cx| {
        shell.close_consoles(cx);
        shell.go(Page::Accounts, cx);
        shell.scroll("accounts").handle.set_offset(point(px(0.), px(0.)));
    });
    // codex@personal's card, signed out: the Sign in button inside its notice, pressed where it was
    // drawn, after scrolling it into view when the cards above it have grown.
    let sign_in = "sign-in codex@personal";
    let _ = crate::controls::take_place(sign_in);
    send(cx, Vec::new());
    let mut place = crate::controls::take_place(sign_in);
    let view = window.update(cx, |shell, _, _| shell.scroll("accounts").handle.bounds()).unwrap_or_default();
    if let Some(below) = place.map(|b| b.bottom() - view.bottom()).filter(|below| *below > px(0.)) {
        let _ = window.update(cx, |shell, _, _| shell.scroll("accounts").handle.set_offset(point(px(0.), -(below + px(24.)))));
        send(cx, Vec::new());
        place = crate::controls::take_place(sign_in);
    }
    if let Some(at) = place.map(|b| b.center()) {
        click(cx, f32::from(at.x), f32::from(at.y));
    } else {
        println!("      the account card's Sign in was not drawn");
    }
    snap(cx, "accounts-sign-in");
    check("Sign in on a signed-out account's card opens the app's sign-in tab", sign_in_tab(cx));
    let one_attempt = window.update(cx, |shell, _, cx| {
        let first = shell.sign_in_console("claude@work", "/tmp", cx)?;
        let second = shell.sign_in_console("claude@work", "/tmp", cx)?;
        let other = shell.sign_in_console("claude@personal", "/tmp", cx)?;
        first.text.lock().unwrap().exit = Some(1);
        let retry = shell.sign_in_console("claude@work", "/tmp", cx)?;
        Some(
            std::sync::Arc::ptr_eq(&first, &second)
                && !std::sync::Arc::ptr_eq(&first, &other)
                && !std::sync::Arc::ptr_eq(&first, &retry)
                && retry.text.lock().unwrap().exit.is_none(),
        )
    });
    check("one live sign-in per account and a fresh attempt after rejection", one_attempt.ok().flatten() == Some(true));
    send(cx, vec![]);
    for c in "Ab_9-Z#fake".chars() {
        let _ = cx.update_window(any, |_, window, cx| {
            window.dispatch_keystroke(Keystroke { modifiers: Modifiers::default(), key: c.to_string(), key_char: Some(c.to_string()) }, cx);
        });
    }
    let private = window.update(cx, |s, window, cx| {
        crate::input::typing(window) && s.sign_in_code.value.text() == "Ab_9-Z#fake" && s.console_input.read(cx).text().is_empty()
    });
    key(cx, "enter");
    let cleared = window.update(cx, |s, _, _| {
        // The demo has no writer. A failed send still clears the secret.
        s.toast = None;
        s.sign_in_code.value.text().is_empty()
    });
    check(
        "sign-in keys stay out of ordinary text and Return clears a failed submission",
        private.ok() == Some(true) && cleared.ok() == Some(true),
    );
    let _ = window.update(cx, |shell, _, cx| {
        shell.close_consoles(cx);
        shell.go(Page::Overview, cx);
        shell.scroll("overview").handle.set_offset(point(px(0.), px(0.)));
    });
    let _ = crate::controls::take_place("overview sign-in codex@personal");
    send(cx, Vec::new());
    // Overview's Account limits: codex@personal's row says Signed out, and its Sign in button
    // opens the same sign-in, not the Accounts page the row itself opens. Pressed where it is drawn.
    match crate::controls::take_place("overview sign-in codex@personal").map(|b| b.center()) {
        Some(at) => click(cx, f32::from(at.x), f32::from(at.y)),
        None => println!("      Overview's Sign in was not drawn"),
    }
    snap(cx, "overview-sign-in");
    let stayed = window.update(cx, |shell, _, _| shell.page == Page::Overview).unwrap_or(false);
    check("Sign in on Overview's signed-out account row opens the sign-in tab", sign_in_tab(cx) && stayed);
    let _ = window.update(cx, |shell, _, cx| {
        shell.close_consoles(cx);
        shell.scroll("accounts").handle.set_offset(point(px(0.), px(0.)));
    });

    // The needs that came in the last five hours are unread: a small dot over the row's icon, on
    // Overview as on Needs you. Opening the row reads it, and the need stays until it is settled.
    let unread = |cx: &mut gpui::AsyncApp| {
        window
            .update(cx, |shell, _, _| {
                let shared = shell.shared().clone();
                let w = shared.world.lock().unwrap_or_else(|e| e.into_inner());
                let needs = crate::views::needs::in_order(&w, &shell.scope);
                (needs.iter().filter(|n| shell.need_unread(n)).count(), needs.len())
            })
            .unwrap_or((0, 0))
    };
    let _ = window.update(cx, |shell, _, cx| {
        shell.unread_after = Some(std::time::SystemTime::now() - Duration::from_secs(5 * 3600));
        shell.needs_seen.clear();
        shell.go(Page::Overview, cx);
        shell.scroll("overview").handle.set_offset(point(px(0.), px(0.)));
    });
    let (unread_first, needs) = unread(cx);
    let dot = drawn_box(any, cx, "need unread").await;
    snap(cx, "overview-unread");
    press_drawn(cx, "need unread").await;
    let (after, still) = unread(cx);
    check(
        "a new need's row has an unread dot that opening the row clears, and the need stays",
        unread_first > 0 && dot.is_some_and(|b| b.size.width <= px(10.)) && after < unread_first && still == needs,
    );
    if after >= unread_first || still != needs {
        println!("      unread {unread_first} of {needs}, then {after} of {still}; dot {dot:?}");
    }
    let _ = window.update(cx, |shell, _, cx| {
        shell.unread_after = None;
        shell.go(Page::Overview, cx);
    });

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
    // The key of the open diff's code line `nth` among those that hold `has`, where a click comments.
    let code_line = |cx: &mut gpui::AsyncApp, has: &str, nth: usize| {
        let rows = window.update(cx, |s, _, _| s.open_rows()).ok().flatten().unwrap_or_default();
        let code = |r: &model::DiffRow| !matches!(r.kind, model::RowKind::File | model::RowKind::Hunk | model::RowKind::Note) && r.text.contains(has);
        let ix = rows.iter().enumerate().filter(|(_, r)| code(r)).nth(nth);
        format!("diff line {}", ix.map_or(0, |(ix, _)| ix))
    };
    let line = code_line(cx, "", 1);
    press_drawn(cx, &line).await;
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
    let review_pending = |cx: &mut gpui::AsyncApp| window.update(cx, |s, _, cx| s.review_blocks_update(cx)).ok();
    check("an unsent commit comment prevents an automatic restart", review_pending(cx) == Some(true));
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
    check("a submitted review no longer holds up a restart", review_pending(cx) == Some(false));
    snap(cx, "comment-sent");
    let linked = window
        .update(cx, |shell, _, _| {
            // On screen, or waiting behind an earlier failure that is still showing.
            let leads = |t: &Option<ui::Toast>| matches!(t, Some(ui::Toast { open: Some(ui::Made::Task { project, id }), .. }) if project == "ledger" && *id == sent);
            let alert = leads(&shell.toast) || (shell.toast.as_ref().is_some_and(|t| t.failed) && leads(&shell.toast_next));
            alert && shell.filed_task("ledger", &sent) == Some(model::TaskState::Todo)
        })
        .unwrap_or(false);
    check("the alert and the comment both lead to the task the comment was filed as", linked);
    // The same on the next shipped commit, sent as it stands: the task it closed goes back to todo,
    // where the simulation's loop would take it at once.
    hold(cx, true);
    let closed = window.update(cx, |shell, _, cx| {
        // One whose task is still there, finished: the simulation files a used title again once
        // every title was used, and the new task replaces the finished one the commit names.
        let found = shell.shared().world.lock().ok().and_then(|w| {
            w.shipped
                .iter()
                .filter(|c| c.project == "ledger" && !c.task.is_empty())
                .skip(1)
                .find(|c| w.project("ledger").and_then(|p| p.find_task(&c.task)).is_some_and(|t| t.state == model::TaskState::Done))
                .map(|c| (c.sha.clone(), c.task.clone()))
        });
        if let Some((sha, _)) = &found {
            shell.open_commit("ledger", sha, cx);
        }
        found
    }).ok().flatten();
    send(cx, Vec::new());
    if let Some((sha, task)) = closed {
        let line = code_line(cx, "", 1);
        press_drawn(cx, &line).await;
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
        // The same commit once its task is gone, as when the simulation files the title again:
        // the send fails as coop's refusal does, and the comment stays unsent.
        let gone = "2026-01-01-a-task-that-is-gone";
        let rename = |cx: &mut gpui::AsyncApp, to: &str| {
            let _ = window.update(cx, |shell, _, _| {
                shell.shared().update(|w| {
                    if let Some(c) = w.shipped.iter_mut().find(|c| c.project == "ledger" && c.sha == sha) {
                        c.task = to.to_string();
                    }
                })
            });
        };
        rename(cx, gone);
        let line = code_line(cx, "", 2);
        press_drawn(cx, &line).await;
        let _ = window.update(cx, |shell, _, cx| shell.comment_input.update(cx, |input, cx| input.set_text("Check the bounds", cx)));
        send(cx, Vec::new());
        send(cx, vec![enter()]);
        let todo = |cx: &mut gpui::AsyncApp| {
            window.update(cx, |shell, _, _| shell.shared().world.lock().map(|w| w.project("ledger").map_or(0, |p| p.tasks.iter().filter(|t| t.state == model::TaskState::Todo).count())).unwrap_or(0)).unwrap_or(0)
        };
        let todo_before = todo(cx);
        let _ = window.update(cx, |shell, _, cx| shell.send_review(cx));
        send(cx, Vec::new());
        let refused = window
            .update(cx, |shell, _, _| shell.toast.as_ref().is_some_and(|t| t.failed && t.text.contains(&format!("No task matching “{gone}”"))))
            .unwrap_or(false);
        let unsent = comments(cx).1.iter().any(|c| c.text == "Check the bounds" && c.sent.is_none());
        check("sending comments on a commit whose task is gone fails as coop does, reopens nothing and keeps them", refused && unsent && todo(cx) == todo_before);
        rename(cx, &task);
        let _ = window.update(cx, |shell, _, cx| shell.discard_review(cx));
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
        // Inside "beta", from where the field itself was drawn: the menu moves with its button.
        let field = window.update(cx, |shell, _, cx| shell.review_note.read(cx).drawn().map(|(bounds, _)| bounds)).ok().flatten().unwrap_or_default();
        let (position, modifiers) = (point(field.left() + px(50.), field.top() + px(10.)), Modifiers::default());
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
    check("a review note holds up an automatic restart", review_pending(cx) == Some(true));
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
    let line = code_line(cx, "maxAttempts", 0);
    press_drawn(cx, &line).await;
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
    // One press on Discard in the Review menu only asks: the comment stays on its line.
    let kept = window
        .update(cx, |s, _, cx| {
            s.run_menu = Some("review");
            s.ask_discard_review(cx);
            let kept = s.discard_asked && s.open_comments().iter().any(|c| c.code.contains("maxAttempts") && c.row.is_some() && c.unsent());
            s.shut_run_menu(cx);
            kept && !s.discard_asked
        })
        .unwrap_or(false);
    check("one press on Discard asks first and keeps the unsent comment on its line", kept);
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
    // What starts may carry the model and effort last used with that agent, as "codex:model" or "codex/effort".
    let codex = |spec: &str| spec == "codex" || spec.starts_with("codex:") || spec.starts_with("codex/");
    if !(started.0 == "claude" && started.1 == "codex" && codex(&started.2)) {
        println!("  one signed-in agent: unread {:?}, shown {:?}, starts {:?}", started.0, started.1, started.2);
    }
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
            if let Some(t) = w
                .projects
                .iter_mut()
                .find(|p| p.name == "orbit-web")
                .and_then(|p| p.tasks.iter_mut().find(|t| t.title == "Calendar setup"))
            {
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
        let id = found?;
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
    // The timeline grouped by label: one row a label, which the arrows reach and Return opens and folds.
    let _ = window.update(cx, |shell, _, cx| {
        shell.page = Page::Tasks;
        shell.close_task(cx);
        shell.scope = Default::default();
        (shell.task_group, shell.timeline_by) = (model::TaskGroup::Timeline, model::TaskGroup::Label);
        shell.timeline_open.clear();
        shell.board_cursor = None;
    });
    send(cx, vec![]);
    let rows = |cx: &mut gpui::AsyncApp| {
        window
            .update(cx, |shell, _, _| {
                let steps = shell.steps.borrow();
                let sets: Vec<String> = steps.iter().filter_map(|(s, ..)| if let ui::ListStep::Set(name) = s { Some(name.clone()) } else { None }).collect();
                (sets, steps.iter().filter(|(s, ..)| matches!(s, ui::ListStep::Task(..))).count())
            })
            .unwrap_or_default()
    };
    let (folded, tasks_folded) = rows(cx);
    check(
        "The Timeline grouped by label lists each label once, No label last, with no task rows while folded",
        folded.len() > 2 && folded.last().map(String::as_str) == Some("No label") && folded.contains(&"docs".to_string()) && tasks_folded == 0,
    );
    let _ = window.update(cx, |shell, window, cx| {
        let list = shell.list_handle(crate::panels::List::Main).clone();
        window.focus(&list, cx);
        cx.notify();
    });
    send(cx, vec![]);
    key(cx, "down");
    send(cx, vec![]);
    let on_first = window.update(cx, |shell, _, _| shell.board_cursor.clone()).ok().flatten();
    key(cx, "enter");
    send(cx, vec![]);
    let (_, tasks_open) = rows(cx);
    let opened = window.update(cx, |shell, _, _| shell.timeline_open.len()).unwrap_or(0);
    key(cx, "enter");
    send(cx, vec![]);
    let (_, tasks_again) = rows(cx);
    check(
        "Down reaches a label's row and Return opens it, then folds it",
        on_first == folded.first().map(|name| ui::ListStep::Set(name.clone())) && opened == 1 && tasks_open > 0 && tasks_again == 0,
    );
    if !(opened == 1 && tasks_open > 0 && tasks_again == 0) { println!("      {on_first_set:?} {opened} {tasks_open} {tasks_again}", on_first_set = folded.first()); }
    // By project the chart is the one it was: no group rows.
    let _ = window.update(cx, |shell, _, cx| (shell.timeline_by = model::TaskGroup::Project, shell.board_cursor = None, cx.notify()));
    send(cx, vec![]);
    check("The Timeline grouped by project has no group rows", rows(cx).0.is_empty() && rows(cx).1 > 0);
    let _ = window.update(cx, |shell, _, _| shell.task_group = model::TaskGroup::State);
    // The timeline: a queued task dropped on one above it goes just before it in the queue.
    let moved = window.update(cx, |shell, _, cx| {
        shell.task_group = model::TaskGroup::Timeline;
        let found = shell.shared().world.lock().ok().and_then(|w| {
            let p = w.project("atlas-api")?;
            let mut todo: Vec<&model::Task> = p.tasks.iter().filter(|t| t.state == model::TaskState::Todo && t.more.priority.is_empty()).collect();
            todo.sort_by(|a, b| a.queue_order().cmp(&b.queue_order()).then_with(|| a.id.cmp(&b.id)));
            Some((todo.first()?.id.clone(), todo.last()?.id.clone()))
        });
        let (first, last) = found?;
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
    // The timeline by keys: the arrows move a ring over its rows, Space picks, Option-Down moves
    // a queued row after the one below it, and Control-Return opens the row's menu with Run in.
    {
        let focus_list = |cx: &mut gpui::AsyncApp| {
            let _ = window.update(cx, |shell, window, cx| {
                let list = shell.list_handle(crate::panels::List::Main).clone();
                window.focus(&list, cx);
                cx.notify();
            });
            send(cx, vec![]);
        };
        let was = window.update(cx, |shell, _, _| (shell.page, shell.scope.clone())).unwrap_or((Page::Tasks, Default::default()));
        let _ = window.update(cx, |shell, _, cx| {
            shell.page = Page::Tasks;
            shell.close_task(cx);
            shell.scope = model::Scope { project: Some("atlas-api".into()), ..Default::default() };
            shell.task_group = model::TaskGroup::Timeline;
            shell.board_cursor = None;
            shell.picked.clear();
            shell.toast = None;
        });
        send(cx, vec![]);
        focus_list(cx);
        key(cx, "down");
        send(cx, vec![]);
        let ringed = window.update(cx, |shell, _, _| shell.board_cursor.is_some() && shell.task.is_none()).unwrap_or(false);
        let queue = window.update(cx, |shell, _, _| shell.timeline_queue.borrow().clone()).unwrap_or_default();
        let on = |cx: &mut gpui::AsyncApp, at: usize| {
            let key = queue.get(at).map(|q| ui::ListStep::Task(q.0.clone(), q.1.clone()));
            let _ = window.update(cx, |shell, _, cx| (shell.board_cursor = key, cx.notify()));
            send(cx, vec![]);
        };
        on(cx, 0);
        key(cx, "space");
        send(cx, vec![]);
        focus_list(cx);
        on(cx, 1);
        key(cx, "space");
        send(cx, vec![]);
        let picked = window.update(cx, |shell, _, _| shell.picked.len()).unwrap_or(0);
        let _ = window.update(cx, |shell, _, cx| {
            shell.picked.clear();
            shell.close_task(cx);
        });
        focus_list(cx);
        on(cx, 0);
        key(cx, "alt-down");
        send(cx, vec![]);
        let moved = window.update(cx, |shell, _, _| shell.toast.as_ref().is_some_and(|t| t.text.contains("after"))).unwrap_or(false);
        focus_list(cx);
        on(cx, 0);
        let _ = crate::controls::take_place("timeline menu new fork");
        key(cx, "ctrl-enter");
        send(cx, vec![]);
        send(cx, vec![]);
        let opened = window.update(cx, |shell, _, _| shell.run_menu == Some(views::timeline::ROW_MENU)).unwrap_or(false);
        snap(cx, "timeline-row-menu");
        let ran = opened && crate::controls::take_place("timeline menu new fork").is_some();
        key(cx, "escape");
        send(cx, vec![]);
        let closed = window.update(cx, |shell, _, _| shell.run_menu.is_none()).unwrap_or(false);
        let ok = ringed && queue.len() >= 2 && picked == 2 && moved && opened && ran && closed;
        check("the timeline by keys: arrows ring a row, Space picks, Option-Down moves a queued row, Control-Return offers Run in", ok);
        if !ok {
            println!("      ringed {ringed} queue {} picked {picked} moved {moved} opened {opened} ran {ran} closed {closed}", queue.len());
        }
        let _ = window.update(cx, |shell, window, cx| {
            // Put the ranks back as they were.
            shell.shared().update(|w| {
                if let Some(p) = w.projects.iter_mut().find(|p| p.name == "atlas-api") {
                    p.tasks.iter_mut().for_each(|t| t.more.rank = 0);
                }
            });
            shell.run_menu = None;
            shell.board_cursor = None;
            shell.picked.clear();
            shell.toast = None;
            shell.close_task(cx);
            (shell.page, shell.scope) = was;
            shell.task_group = model::TaskGroup::State;
            window.blur(cx);
        });
        send(cx, vec![]);
    }
    // What the pointer shows, by keys. The row the arrows are on says its whole title once the
    // keyboard has rested on it; a timeline row shows its bar's card; a toast with a button is
    // the first Tab stop and stays while the keyboard is on it.
    {
        let was = window.update(cx, |shell, _, _| (shell.page, shell.scope.clone())).unwrap_or((Page::Tasks, Default::default()));
        let tip = |cx: &mut gpui::AsyncApp, group: model::TaskGroup| {
            let _ = window.update(cx, |shell, _, cx| {
                shell.page = Page::Tasks;
                shell.close_task(cx);
                shell.scope = model::Scope { project: Some("atlas-api".into()), ..Default::default() };
                shell.task_group = group;
                shell.board_cursor = None;
                shell.toast = None;
                cx.notify();
            });
            send(cx, vec![]);
            let _ = window.update(cx, |shell, window, cx| {
                let list = shell.list_handle(crate::panels::List::Main).clone();
                window.focus(&list, cx);
                cx.notify();
            });
            send(cx, vec![]);
            key(cx, "down");
            let _ = window.update(cx, |shell, _, cx| (shell.rest(), cx.notify()));
            send(cx, vec![]);
            send(cx, vec![]);
            window.update(cx, |shell, window, _| shell.focus_tip(window).map(|t| t.0.to_string())).ok().flatten()
        };
        let card = tip(cx, model::TaskGroup::State);
        let bar = tip(cx, model::TaskGroup::Timeline);
        let rows_ok = card.as_ref().is_some_and(|t| !t.is_empty()) && bar.as_ref().is_some_and(|t| t.contains('\n'));
        check("the row the arrows rest on says its title, and a timeline row shows its bar's card", rows_ok);
        // Right on that row steps to a part of its bar, whose card replaces the bar's; stepping
        // past the last part is the whole bar again.
        // Not every bar has parts: a task with no recorded state has only its bar. Go down to one that has.
        let mut parts = window.update(cx, |shell, _, _| shell.timeline_parts.get()).unwrap_or(0);
        for _ in 0..16 {
            if parts > 0 {
                break;
            }
            key(cx, "down");
            send(cx, vec![]);
            send(cx, vec![]);
            parts = window.update(cx, |shell, _, _| shell.timeline_parts.get()).unwrap_or(0);
        }
        let bar = window.update(cx, |shell, window, _| shell.focus_tip(window).map(|t| t.0.to_string())).ok().flatten();
        key(cx, "right");
        send(cx, vec![]);
        send(cx, vec![]);
        let part = window.update(cx, |shell, window, _| (shell.timeline_part.get(), shell.focus_tip(window).map(|t| t.0.to_string()))).ok();
        let stepped = match &part {
            Some((Some(0), Some(says))) => parts > 0 && Some(says) != bar.as_ref(),
            _ => false,
        };
        check("Right on a timeline row shows the card of a part of its bar", stepped);
        if !stepped {
            println!("      parts {parts} part {part:?}");
        }
        let _ = window.update(cx, |shell, _, cx| (shell.timeline_part.set(None), cx.notify()));
        if !rows_ok {
            println!("      card {card:?} bar {bar:?}");
        }
        let _ = window.update(cx, |shell, window, cx| {
            shell.board_cursor = None;
            shell.task_group = model::TaskGroup::State;
            window.blur(cx);
            shell.say("Made the task", cx);
            if let Some(toast) = shell.toast.as_mut() {
                toast.open = Some(ui::Made::Task { project: "atlas-api".into(), id: "none".into() });
            }
        });
        send(cx, vec![]);
        key(cx, "tab");
        send(cx, vec![]);
        send(cx, vec![]);
        let toast_ok = window.update(cx, |shell, window, cx| shell.toast.is_some() && shell.toast_focus.contains_focused(window, cx) && shell.toast_keyed).unwrap_or(false);
        check("a toast with a button is the first Tab stop and is held while the keyboard is on it", toast_ok);
        let _ = window.update(cx, |shell, window, cx| {
            shell.toast = None;
            (shell.page, shell.scope) = was;
            window.blur(cx);
            cx.notify();
        });
        send(cx, vec![]);
    }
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
    // The zoom buttons beside the ranges: in, out again to the range, and no further than the chart goes.
    let zoomed = window
        .update(cx, |shell, _, cx| {
            let was = (shell.timeline_days, shell.timeline_scale, shell.timeline_pan);
            (shell.timeline_days, shell.timeline_scale, shell.timeline_pan) = (7, 1.0, 0.0);
            shell.timeline_zoom(1.5, cx);
            let closer = views::timeline::span(shell) < 7.0;
            shell.timeline_zoom(1.0 / 1.5, cx);
            let back = (views::timeline::span(shell) - 7.0).abs() < 1e-6 && shell.timeline_pan.abs() < 1e-6;
            (0..40).for_each(|_| shell.timeline_zoom(1.5, cx));
            let stops = views::timeline::can_zoom(shell) == (false, true);
            (shell.timeline_days, shell.timeline_scale, shell.timeline_pan) = was;
            closer && back && stops
        })
        .unwrap_or(false);
    check("the timeline's zoom buttons zoom in, back out to the range, and stop at the closest view", zoomed);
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
    let drawn_open = |cx: &mut gpui::AsyncApp| {
        let key = open.as_ref().map(|(p, id)| format!("{p}\t{id}"));
        window.update(cx, |shell, _, _| {
            let anchor = shell.timeline_anchor.take();
            shell.timeline_anchor.replace(anchor.clone());
            key.is_some() && anchor.map(|a| a.0) == key
        }).unwrap_or(false)
    };
    draw_until(any, cx, "the timeline draws the open task's row", drawn_open).await;
    send(cx, vec![]);
    // A trackpad pinch over the chart zooms it; one over the task titles beside it does nothing.
    let pinch = |cx: &mut gpui::AsyncApp, x: f32, y: f32| {
        let position = point(px(x), px(y));
        let modifiers = Modifiers::default();
        send(
            cx,
            vec![
                PlatformInput::MouseMove(MouseMoveEvent { position, pressed_button: None, modifiers }),
                PlatformInput::Pinch(gpui::PinchEvent { position, delta: 0.3, modifiers, phase: gpui::TouchPhase::Moved }),
            ],
        );
    };
    let zoom_now = |cx: &mut gpui::AsyncApp| window.update(cx, |shell, _, _| (shell.timeline_scale, shell.timeline_pan)).unwrap_or_default();
    let chart = window.update(cx, |shell, _, _| shell.timeline_box.get()).unwrap_or_default();
    let (left, top, wide) = (f32::from(chart.origin.x), f32::from(chart.origin.y), f32::from(chart.size.width));
    pinch(cx, left - 40., top + 200.);
    let beside = zoom_now(cx);
    pinch(cx, left + wide * 0.25, top + 200.);
    let over = zoom_now(cx);
    check("a trackpad pinch over the timeline's chart zooms it in, and one over the titles does not", beside == (1.0, 0.0) && over.0 < 1.0);
    if !(beside == (1.0, 0.0) && over.0 < 1.0) { println!("      chart {chart:?} beside {beside:?} over {over:?}"); }
    let _ = window.update(cx, |shell, _, cx| {
        (shell.timeline_scale, shell.timeline_pan) = (1.0, 0.0);
        cx.notify();
    });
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
        // A pan is not animated: the first frame at the new pan moves the rows.
        draw_until(any, cx, "the timeline draws the open task's row at the new pan", drawn_open).await;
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
    // A commit mark's tooltip is a card that lists what the commit changed. The simulation holds
    // still meanwhile: a task it finishes moves rows and a commit it adds can change which mark is
    // the first that waited, after the list was scrolled to that mark's row.
    hold(cx, true);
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
    if card.is_none() {
        // What the pointer found instead: a shared card means the mark stood in a run of marks.
        let seen = window.update(cx, |shell, _, _| {
            let row = shell.timeline_marks.borrow().iter().find(waited).map(|m| m.0);
            let marks: Vec<_> = shell.timeline_marks.borrow().iter().filter(|m| Some(m.0) == row).copied().collect();
            (shell.stack_card.borrow().is_some(), marks)
        });
        println!("      shared card open, marks in its row: {seen:?}");
    }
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
    // The demo's two releases, hours apart, are two lines under one label below the dates.
    let _ = window.update(cx, |shell, _, cx| {
        shell.scroll("timeline").handle.set_offset(point(px(0.), px(0.)));
        shell.release_card.replace(None);
        cx.notify();
    });
    let label = point_until(
        window,
        cx,
        "the first release label",
        |shell| {
            let (x, ..) = shell.timeline_releases.borrow().first().cloned()?;
            let area = shell.timeline_box.get();
            Some(point(area.origin.x + px(x + 14.), area.origin.y + px(42.)))
        },
        |shell| !shell.timeline_releases.borrow().is_empty(),
    )
    .await;
    let merged = window.update(cx, |shell, _, _| shell.timeline_releases.borrow().iter().any(|r| r.1 == "v2.3.0" && r.2 == 1));
    // A click on the merged label lists its releases, newest first, and a click on a row shows
    // that release's tasks.
    if let Some(at) = label {
        click(cx, f32::from(at.x), f32::from(at.y));
    }
    let _ = crate::controls::take_places("release group row ");
    send(cx, Vec::new());
    snap(cx, "release-list");
    let listed = window.update(cx, |shell, _, _| shell.run_menu == Some("release-group") && shell.release_group == "v2.3.0").unwrap_or(false);
    let rows = crate::controls::take_places("release group row ");
    if let Some((_, row)) = rows.iter().find(|(i, _)| i == "0") {
        click(cx, f32::from(row.center().x), f32::from(row.center().y));
    }
    let picked = window.update(cx, |shell, _, _| shell.task_release.clone()).ok().flatten();
    let _ = window.update(cx, |shell, _, cx| {
        shell.task_release = None;
        shell.run_menu = None;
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
        "a fork's commit that is not merged is a ring whose tooltip names the fork",
        waits.as_ref().is_some_and(|c| c.shipped.first().is_some_and(|s| s.starts_with("In fork ") && s.ends_with(", not merged"))),
    );
    if waits.is_none() { println!("      at {ring:?}"); }
    check(
        "close releases are lines under one label, and a click on it lists each tag",
        merged.unwrap_or(false) && listed && rows.len() == 2,
    );
    if !listed { println!("      at {label:?}, {} rows", rows.len()); }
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
        "a click on the first row of a merged release label's list shows the tasks of its newest tag",
        picked == Some(model::ReleasePick::Tag("atlas-api".into(), "v2.3.0".into())),
    );
    let _ = window.update(cx, |shell, _, cx| shell.show_agent("atlas-api", cx));
    let automatic = |cx: &mut gpui::AsyncApp| window.update(cx, |s, _, _| s.project_threads.get("atlas-api").map(|t| t.automatic())).ok().flatten();
    let off = automatic(cx) == Some(false);
    let opened = press_drawn(cx, "agent quick settings").await;
    let enabled = press_drawn(cx, "agent auto forks").await && automatic(cx) == Some(true);
    let disabled = press_drawn(cx, "agent auto forks").await && automatic(cx) == Some(false);
    check("Quick settings opts this conversation in and out of automatic forks", off && opened && enabled && disabled);
    key(cx, "escape");
    // Escape lets go of the agent drawer's field; a second Escape closes the drawer.
    let _ = window.update(cx, |shell, window, cx| {
        shell.show_agent("atlas-api", cx);
        let field = gpui::Focusable::focus_handle(shell.agent_input.read(cx), cx);
        window.focus(&field, cx);
    });
    send(cx, Vec::new());
    key(cx, "escape");
    send(cx, Vec::new());
    let kept = window.update(cx, |s, _, _| s.agent_open.is_some()).unwrap_or(false);
    key(cx, "escape");
    send(cx, Vec::new());
    check(
        "the first Escape in the agent drawer leaves its field, the second closes the drawer",
        kept && window.update(cx, |s, _, _| s.agent_open.is_none()).unwrap_or(false),
    );
    // Up and Down step through a page's rows, and the sidebar's after a click in it.
    let was_open = window.update(cx, |s, _, _| (s.page, s.landing.clone(), s.task.clone(), s.need_cursor.clone(), s.scope.clone())).ok();
    let rows = |cx: &mut gpui::AsyncApp, page: Page| {
        let _ = window.update(cx, |shell, window, cx| {
            shell.landing = None;
            shell.task = None;
            shell.board_cursor = None;
            shell.need_cursor = None;
            shell.go(page, cx);
            window.blur(cx);
        });
        send(cx, Vec::new());
        let steps = |cx: &mut gpui::AsyncApp| {
            window
                .update(cx, |s, _, _| {
                    let rows: Vec<_> = s.steps.borrow().iter().filter(|(r, ..)| !matches!(r, crate::ui::ListStep::Scope(..))).map(|(r, ..)| r.clone()).collect();
                    // On the board the arrows move their own cursor and open no card.
                    let task = match &s.board_cursor {
                        Some(crate::ui::ListStep::Task(p, id)) => Some((p.clone(), id.clone())),
                        _ => s.task.clone(),
                    };
                    let on = match (&s.landing, &task, &s.need_cursor) {
                        (Some(l), ..) => rows.iter().position(|r| *r == crate::ui::ListStep::Landing(l.clone())),
                        (_, Some((p, id)), _) => rows.iter().position(|r| *r == crate::ui::ListStep::Task(p.clone(), id.clone())),
                        (.., Some(key)) => rows.iter().position(|r| *r == crate::ui::ListStep::Need(key.clone())),
                        _ => None,
                    };
                    (rows.len(), on)
                })
                .unwrap_or((0, None))
        };
        key(cx, "down");
        let first = steps(cx);
        key(cx, "down");
        let second = steps(cx);
        key(cx, "up");
        let back = steps(cx);
        // A page may open its first row by itself; Down then chooses the one after it.
        let ok = first.0 >= 2 && first.1.is_some() && second.1 == first.1.map(|i| i + 1) && back.1 == first.1;
        if !ok {
            println!("  arrows on {page:?}: {first:?} then {second:?} then back {back:?}");
        }
        ok
    };
    let review_rows = rows(cx, Page::Review);
    let task_rows = rows(cx, Page::Tasks);
    let need_rows = rows(cx, Page::Needs);
    key(cx, "enter");
    send(cx, Vec::new());
    let need_opened = state(cx).0 != Page::Needs || state(cx).1;
    if !need_opened {
        println!("  Return on a need: still on Needs with nothing open");
    }
    check(
        "Up and Down choose the Review list's rows, the Tasks board's cards and the needs, and Return opens a need",
        review_rows && task_rows && need_rows && need_opened,
    );
    let _ = window.update(cx, |shell, window, cx| {
        shell.task = None;
        shell.set_scope(None, None, cx);
        window.focus(&shell.rail_focus, cx);
    });
    send(cx, Vec::new());
    // In the sidebar the arrows only move: nothing is filtered until Return chooses the row.
    key(cx, "down");
    let moved_only = window.update(cx, |s, _, _| s.scope.project.is_none()).unwrap_or(false);
    key(cx, "enter");
    let narrowed = window.update(cx, |s, window, cx| s.scope.project.is_some() && s.panel_now(window, cx) == crate::panels::Panel::Page).unwrap_or(false);
    let _ = window.update(cx, |shell, window, cx| window.focus(&shell.rail_focus, cx));
    send(cx, Vec::new());
    key(cx, "up");
    key(cx, "up");
    key(cx, "enter");
    check(
        "after a click in the sidebar, Up and Down move through its projects and Return chooses one",
        moved_only && narrowed && window.update(cx, |s, _, _| s.scope.project.is_none()).unwrap_or(false),
    );
    // A press in a side panel gives the arrows back to the page, as one in the page does.
    let _ = window.update(cx, |shell, _, cx| {
        shell.go(Page::Tasks, cx);
        let first = shell.shared().world.lock().ok().and_then(|w| w.projects.iter().find_map(|p| p.tasks.first().map(|t| (p.name.clone(), t.id.clone()))));
        if let Some((project, id)) = first {
            shell.open_task(&project, &id, cx);
        }
    });
    send(cx, Vec::new());
    let _ = window.update(cx, |shell, window, cx| window.focus(&shell.rail_focus, cx));
    // The middle of the task's panel, which takes the window's right edge.
    let (width, height) = window.update(cx, |_, window, _| (f32::from(window.viewport_size().width), f32::from(window.viewport_size().height))).unwrap_or((1440., 900.));
    click(cx, width - ui::PANEL_WIDTH / 2., height / 2.);
    check(
        "a press in a task's side panel gives Up and Down back to the page",
        window.update(cx, |s, window, _| s.task.is_some() && !s.rail_focus.is_focused(window)).unwrap_or(false),
    );
    // Filter to a kind the simulation never changes. Otherwise the first or last row
    // can disappear or change identity when a simulated fork finishes.
    let need = |n: usize| model::Need {
        kind: model::NeedKind::Disk, title: format!("Self-test need {n}"), project: "atlas-api".into(),
        detail: String::new(), since: None, action: "Show storage", argv: Vec::new(), task: None, fork: None,
    };
    let filter = window.update(cx, |shell, window, cx| {
        shell.task = None;
        shell.demo.update(|w| w.needs.extend((1..=30).map(need)));
        shell.go(Page::Needs, cx);
        shell.need_cursor = None;
        window.blur(cx);
        shell.needs_kind.replace(model::NeedKind::Disk)
    }).ok().flatten();
    let in_view = async |cx: &mut gpui::AsyncApp, n: usize| {
        let expected = crate::ui::need_key(&need(n));
        let _ = crate::controls::take_place("chosen need");
        let mut bounds = None;
        let shown = draw_until(any, cx, &format!("need {n} is fully in view"), |cx| {
            let row = crate::controls::take_place("chosen need");
            bounds = window.update(cx, |s, _, _| {
                let handle = s.scroll("needs").handle;
                (s.need_cursor.as_ref() == Some(&expected), row, handle.bounds(), handle.offset(), handle.max_offset())
            }).ok();
            matches!(bounds, Some((true, Some(row), view, _, max)) if max.y > px(0.) && row.size.height > px(0.)
                && row.top() >= view.top() - px(1.) && row.bottom() <= view.bottom() + px(1.))
        }).await;
        if !shown {
            println!("     need {n} selected, row, viewport, offset and max: {bounds:?}");
        }
        shown
    };
    send(cx, Vec::new());
    key(cx, "up");
    check("Up brings the last need fully into view", in_view(cx, 30).await);
    let _ = window.update(cx, |shell, _, _| {
        shell.need_cursor = None;
        let handle = shell.scroll("needs").handle;
        handle.set_offset(point(px(0.), -handle.max_offset().y));
    });
    send(cx, Vec::new());
    key(cx, "down");
    check("Down brings the first need fully into view", in_view(cx, 1).await);
    let _ = window.update(cx, |shell, _, _| {
        shell.needs_kind = filter;
        shell.demo.update(|w| w.needs.retain(|n| !n.title.starts_with("Self-test need")));
    });
    // The checks after these read the page and the open item they had.
    let _ = window.update(cx, |shell, window, cx| {
        window.blur(cx);
        if let Some((page, landing, task, need, scope)) = was_open {
            shell.set_scope(scope.project, scope.run, cx);
            shell.go(page, cx);
            (shell.landing, shell.task, shell.need_cursor) = (landing, task, need);
        }
    });
    send(cx, Vec::new());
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
    // The × of a working agent's tab arms on the first press and stops it on the second.
    let tab_stop = window
        .update(cx, |shell, _, cx| {
            let busy = acp::Thread::shown(vec![acp::Item::You("Start".into())], acp::State::Working);
            shell.close_talk_tab("talk-tab\tselftest".into(), &busy, cx);
            let first = !busy.is_away() && shell.delete_waits("talk-tab\tselftest");
            shell.close_talk_tab("talk-tab\tselftest".into(), &busy, cx);
            (first, busy.is_away())
        })
        .unwrap_or((false, false));
    check("a working agent's tab × asks for a second press before it stops the agent", tab_stop == (true, true));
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
            let cleared = shell.agent_input.read(cx).content.is_empty();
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
    // Send now in each of the three conversations: the answer in progress stops, the chosen
    // message goes next with a mark on the stopped answer, and the rest follow in order. Send
    // all now sends every waiting message as one; messages that cannot go together stop nothing.
    let interrupts = window
        .update(cx, |shell, _, cx| {
            use crate::queue::{BETWEEN, Queued, To};
            let msg = |text: &str| Queued { auto_forks: None, id: 0, text: text.into(), files: Vec::new(), dir: String::new() };
            let said = |t: &acp::Thread| -> Vec<String> {
                t.items().iter().filter_map(|i| match i { acp::Item::You(t) => Some(t.clone()), _ => None }).collect()
            };
            let mut fails = Vec::new();
            for to in [
                To::Task("atlas-api".into(), "selftest-interrupt".into()),
                To::Agent("atlas-api".into()),
                To::Fork("atlas-api".into(), "selftest-interrupt".into()),
            ] {
                let busy = || acp::Thread::shown(vec![acp::Item::You("Start".into())], acp::State::Working);
                let put = |shell: &mut Shell, thread: Arc<acp::Thread>| match &to {
                    To::Task(p, i) => shell.threads.insert((p.clone(), i.clone()), thread),
                    To::Agent(p) => shell.project_threads.insert(p.clone(), thread),
                    To::Fork(p, f) => shell.fork_threads.insert((p.clone(), f.clone()), thread),
                };
                let thread = busy();
                let kept = put(shell, thread.clone());
                for text in ["A", "B", "C"] {
                    shell.queues.add(to.clone(), msg(text));
                }
                let b = shell.queues.line(&to).map(|l| l.items[1].id).unwrap_or_default();
                shell.send_now(to.clone(), vec![b], cx);
                let marked = thread.items().iter().any(|i| matches!(i, acp::Item::Coop(t) if t.contains("interrupted this answer")));
                let left: Vec<String> = shell.queues.line(&to).map(|l| l.items.iter().map(|m| m.text.clone()).collect()).unwrap_or_default();
                for _ in 0..3 {
                    shell.deliver_queued(cx);
                }
                if !(marked && left == ["A", "C"] && said(&thread) == ["Start", "B", "A", "C"]) {
                    fails.push(format!("{to:?}: marked {marked}, left {left:?}, said {:?}", said(&thread)));
                }
                // Send all now: one message, in order, each kept whole.
                let thread = busy();
                put(shell, thread.clone());
                for text in ["X", "Y"] {
                    shell.queues.add(to.clone(), msg(text));
                }
                let all: Vec<u64> = shell.queues.line(&to).map(|l| l.items.iter().map(|m| m.id).collect()).unwrap_or_default();
                shell.send_now(to.clone(), all, cx);
                if said(&thread) != ["Start".to_string(), format!("X{BETWEEN}Y")] || shell.queues.line(&to).is_some() {
                    fails.push(format!("{to:?} all: said {:?}", said(&thread)));
                }
                // Two files of one name cannot go as one: the answer goes on, and both wait with the reason.
                let thread = busy();
                put(shell, thread.clone());
                for path in ["/tmp/one/x.png", "/tmp/two/x.png"] {
                    shell.queues.add(to.clone(), Queued { files: vec![("x.png".into(), path.into())], ..msg("[@x.png]") });
                }
                let all: Vec<u64> = shell.queues.line(&to).map(|l| l.items.iter().map(|m| m.id).collect()).unwrap_or_default();
                shell.send_now(to.clone(), all, cx);
                let refused = shell.queues.line(&to).is_some_and(|l| l.items.len() == 2 && l.paused.as_deref().is_some_and(|why| why.contains("x.png")));
                if !(refused && thread.busy()) {
                    fails.push(format!("{to:?} refused: {refused}, busy {}", thread.busy()));
                }
                for id in shell.queues.line(&to).map(|l| l.items.iter().map(|m| m.id).collect::<Vec<_>>()).unwrap_or_default() {
                    shell.queues.remove(&to, id);
                }
                match (&to, kept) {
                    (To::Agent(p), Some(kept)) => {
                        shell.project_threads.insert(p.clone(), kept);
                    }
                    (To::Task(p, i), _) => {
                        shell.threads.remove(&(p.clone(), i.clone()));
                    }
                    (To::Fork(p, f), _) => {
                        shell.fork_threads.remove(&(p.clone(), f.clone()));
                    }
                    _ => {}
                }
            }
            fails
        })
        .unwrap_or_else(|_| vec!["the window closed".into()]);
    check("Send now and Send all now interrupt the answer and deliver in order in all three conversations", interrupts.is_empty());
    for fail in &interrupts {
        println!("      {fail}");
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
    // A send during a turn grows the queue but leaves the transcript revision alone.
    let _ = window.update(cx, |shell, _, cx| {
        let items = vec![acp::Item::You("Start".into()), acp::Item::Agent("A line of the answer.\n\n".repeat(40))];
        shell.project_threads.insert("atlas-api".into(), acp::Thread::shown(items, acp::State::Working));
        shell.show_agent("atlas-api", cx);
        shell.step_talk(false, "end", cx);
    });
    let position = |cx: &mut gpui::AsyncApp| {
        send(cx, Vec::new());
        window.update(cx, |shell, _, _| {
            let h = shell.scroll("agent-thread").handle;
            (h.bounds().size.height, h.max_offset().y + h.offset().y, h.offset().y, shell.project_threads["atlas-api"].rev())
        }).unwrap()
    };
    let before_queue = position(cx);
    let enqueue = |cx: &mut gpui::AsyncApp| {
        let _ = window.update(cx, |shell, _, cx| {
            shell.agent_input.update(cx, |i, cx| i.set_text("Check the tests too", cx));
            shell.send_agent(cx);
        });
        position(cx)
    };
    let after = enqueue(cx);
    check("a queued message keeps the last line visible", before_queue.2 < px(0.) && before_queue.0 > after.0 && after.1 <= px(1.) && before_queue.3 == after.3);
    snap(cx, "chat-pinned");
    let _ = window.update(cx, |shell, _, cx| shell.step_talk(false, "start", cx));
    let top = position(cx);
    let grown = enqueue(cx);
    check("another queued message leaves scrollback alone", top.1 > px(1.) && grown.2 == top.2 && grown.0 < top.0);
    let _ = window.update(cx, |shell, _, _| {
        let scroll = shell.scroll("agent-thread");
        scroll.grab.set(Some((px(0.),px(0.))));
        scroll.handle.set_offset(point(px(0.), -scroll.handle.max_offset().y));
    });
    send(cx, Vec::new());
    let _ = window.update(cx, |shell, _, _| {
        shell.scroll("agent-thread").grab.set(None);
        let to = crate::queue::To::Agent("atlas-api".into());
        while let Some(id) = shell.queues.line(&to).and_then(|l| l.items.first()).map(|m| m.id) {
            shell.queues.remove(&to, id);
        }
    });
    let restored = position(cx);
    check("dragging back to the end restores follow", restored.0 > grown.0 && restored.1 <= px(1.) && enqueue(cx).1 <= px(1.));
    let _ = window.update(cx, |shell, _, _| {
        let to = crate::queue::To::Agent("atlas-api".into());
        if let Some(id) = shell.queues.line(&to).and_then(|l| l.items.first()).map(|m| m.id) {
            shell.queues.remove(&to, id);
        }
    });
    // A question deep inside a long answer: the arrow toward it knows its line, and a press on
    // it brings that line into view.
    let _ = window.update(cx, |shell, _, cx| {
        let rest: String = (1..=40).map(|n| format!("Step {n} of the plan changes one module and its test.\n\n")).collect();
        let items = vec![
            acp::Item::You("Clean up the export code.".into()),
            acp::Item::Agent(format!("I can do it two ways.\n\n{rest}Should the old CSV columns stay, or may I drop them?\n\n{rest}That is the whole plan.")),
        ];
        shell.project_threads.insert("atlas-api".into(), acp::Thread::shown(items, acp::State::Waiting));
        shell.show_agent("atlas-api", cx);
    });
    for _ in 0..4 {
        send(cx, Vec::new());
    }
    // Where the question is, against the view: above it at first, inside it after the press.
    let seen = |cx: &mut gpui::AsyncApp| {
        window
            .update(cx, |shell, _, _| {
                let handle = shell.scroll("agent-thread").handle;
                let (top, bottom) = (f32::from(handle.bounds().top()), f32::from(handle.bounds().bottom()));
                let moved = f32::from(handle.offset().y) - shell.agent_used.get();
                let needs: Vec<f32> = shell.needs_of(&shell.agent_tops).iter().map(|t| t + moved).collect();
                (needs.len(), needs.iter().any(|t| *t < top), needs.iter().any(|t| *t >= top && *t < bottom))
            })
            .unwrap_or_default()
    };
    let far = seen(cx);
    snap(cx, "agent-question-above");
    let _ = window.update(cx, |shell, _, cx| shell.step_need("agent-thread", false, cx));
    for _ in 0..4 {
        send(cx, Vec::new());
    }
    let near = seen(cx);
    snap(cx, "agent-question-shown");
    check("the arrow toward an agent's open question knows the question's line and goes to it", far == (1, true, false) && near == (1, false, true));
    if far != (1, true, false) || near != (1, false, true) {
        println!("      far {far:?}, near {near:?}");
    }
    // An agent's startup is a row of the background work list. A press opens its steps under
    // it, each with its time; no line about it stands in the conversation.
    let steps = window
        .update(cx, |shell, _, cx| {
            let thread = acp::Thread::shown(vec![acp::Item::You("Start".into())], acp::State::Starting);
            #[cfg(feature = "shots")]
            thread.show_startup(false);
            let steps = thread.startup_breakdown().len();
            shell.project_threads.insert("atlas-api".into(), thread);
            shell.show_agent("atlas-api", cx);
            shell.run_menu = None;
            shell.toggle_work_list(cx);
            steps
        })
        .unwrap_or_default();
    let row = drawn_box(any, cx, "work row Start Super Agent · atlas-api").await;
    if let Some(at) = row.map(|b| b.center()) {
        click(cx, f32::from(at.x), f32::from(at.y));
    }
    let shown = drawn_box(any, cx, "startup steps").await;
    // The list grows upward from the strip, so only that the steps are drawn is checked.
    let opened = steps >= 4 && row.is_some() && shown.is_some();
    check("a press on an agent's startup in the background work list shows its steps under it", opened);
    if !opened {
        println!("      steps {steps}, row {row:?}, shown {shown:?}");
    }
    let _ = window.update(cx, |shell, _, cx| {
        shell.run_menu = None;
        shell.startup_shown = None;
        cx.notify();
    });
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
        // The simulation is held still for the gestures: a step between them adds or drops a
        // connection row, which moves the list's end under a list that stands at it.
        let ran = window.update(cx, |shell, _, _| shell.shared().active.swap(false, std::sync::atomic::Ordering::Relaxed)).unwrap_or(true);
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
        let _ = window.update(cx, |shell, _, _| shell.shared().active.store(ran, std::sync::atomic::Ordering::Relaxed));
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
        hold(cx, true);
        let found = window.update(cx, |shell, _, cx| {
            let found = shell.shared().world.lock().ok().and_then(|mut w| {
                // The demo recycles completed tasks, leaving their commits in history.
                let one = w
                    .shipped
                    .iter()
                    .find(|c| {
                        w.project(&c.project)
                            .and_then(|p| p.find_task(&c.task))
                            .is_some_and(|t| t.state == model::TaskState::Done && t.fork.is_none())
                    })?
                    .clone();
                w.shipped.retain(|c| c.project != one.project || c.task != one.task);
                for i in 0..12 {
                    w.shipped.push(model::Shipped { sha: format!("{:040x}", i + 1), subject: format!("Change {}", i + 1), ..one.clone() });
                }
                // As `Shared::update` marks a change.
                w.revision += 1;
                Some((one.project, one.task))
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
        let ok = found.is_some() && (shown - 130.).abs() < 2. && room > 300. && under > 200. && at_end && opened;
        check("a task's long Changes list scrolls inside its card, and its last commit opens", ok);
        if !ok {
            println!("      found {found:?} shown {shown} room {room} under {under} at_end {at_end} last {last:?} opened {opened}");
        }
        let _ = window.update(cx, |shell, _, cx| shell.close_task(cx));
        // A task's panel with a conversation is one Tab stop: Page Up and End scroll it, Return
        // puts the caret in a message and Escape comes back to the panel.
        let stop = window.update(cx, |shell, window, cx| {
            shell.landing = None;
            let (project, task) = found.clone()?;
            let said = "A paragraph of the answer.\n\n".repeat(40);
            let linked = format!("{said}See [the notes](https://example.com/notes) and [the plan](https://example.com/plan).");
            let items = vec![acp::Item::You("Start".into()), acp::Item::Agent(said.clone()), acp::Item::You("More".into()), acp::Item::Agent(linked)];
            shell.threads.insert((project.clone(), task.clone()), acp::Thread::shown(items, acp::State::Waiting));
            shell.open_task(&project, &task, cx);
            let stop = shell.scroll_stop("task-body", cx);
            window.focus(&stop, cx);
            cx.notify();
            Some(stop)
        }).ok().flatten();
        send(cx, Vec::new());
        send(cx, Vec::new());
        let body_y = |cx: &mut gpui::AsyncApp| window.update(cx, |s, _, _| f32::from(s.scroll("task-body").handle.offset().y)).unwrap_or(0.);
        key(cx, "end");
        send(cx, Vec::new());
        let ended = body_y(cx);
        // Left goes to the last link in view and shows its preview; a scroll takes it away.
        send(cx, Vec::new());
        key(cx, "left");
        send(cx, Vec::new());
        let linked = window.update(cx, |s, _, _| s.talk_link.as_ref().map(|l| l.2.clone())).ok().flatten();
        key(cx, "left");
        send(cx, Vec::new());
        let before = window.update(cx, |s, _, _| s.talk_link.as_ref().map(|l| l.2.clone())).ok().flatten();
        let links_ok = linked.as_ref().is_some_and(|t| t.contains("plan")) && before.as_ref().is_some_and(|t| t.contains("notes"));
        check("Left and Right on a conversation go from link to link", links_ok);
        if !links_ok {
            println!("      linked {linked:?} before {before:?}");
        }
        key(cx, "pageup");
        let paged = body_y(cx);
        key(cx, "enter");
        send(cx, Vec::new());
        let in_text = window
            .update(cx, |s, window, cx| s.readers.borrow().values().any(|(f, _)| gpui::Focusable::focus_handle(f.read(cx), cx).is_focused(window)))
            .unwrap_or(false);
        key(cx, "escape");
        send(cx, Vec::new());
        let back = stop.is_some_and(|stop| window.update(cx, |_, window, _| stop.is_focused(window)).unwrap_or(false));
        let ok = paged > ended + 50. && in_text && back;
        check("a conversation is one Tab stop: End and Page Up scroll it, Return goes into a message and Escape comes back", ok);
        if !ok {
            println!("      ended {ended} paged {paged} in_text {in_text} back {back}");
        }
        let _ = window.update(cx, |shell, _, cx| shell.close_task(cx));
        hold(cx, false);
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
        let ok = match live::spawn_in_terminal("/tmp", &ask, false) {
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
    // A paragraph of the open task's own text carries the reply mark an agent's message has: a
    // press quotes it above the draft in the task's message box and sends nothing. The list
    // button then hides the board, the task's file takes its place, and Escape brings it back.
    {
        let _ = window.update(cx, |shell, _, cx| {
            shell.thread_input.update(cx, |i, cx| i.set_text("", cx));
            cx.notify();
        });
        send(cx, Vec::new());
        let marked = |cx: &mut gpui::AsyncApp| {
            window
                .update(cx, |shell, _, cx| {
                    let readers = shell.readers.borrow();
                    let mut marked: Vec<_> = readers
                        .iter()
                        .filter(|(key, (field, _))| key.0 == crate::ui::DOC_READERS && field.read(cx).replies() != crate::input::Replies::No)
                        .map(|(key, (field, _))| (*key, field.clone()))
                        .collect();
                    marked.sort_by_key(|(key, _)| *key);
                    marked.into_iter().map(|(_, field)| field).find(|field| field.read(cx).text().split_whitespace().count() > 3)
                })
                .ok()
                .flatten()
        };
        let para = marked(cx);
        let text = para.as_ref().map(|field| cx.update(|cx| field.read(cx).text())).unwrap_or_default();
        let sent_before = window.update(cx, |shell, _, _| shell.open_thread().map_or(0, |t| t.items().len())).unwrap_or(0);
        if let Some(field) = &para {
            let _ = field.update(cx, |_, cx| cx.emit(crate::input::ReplyPara(text.clone())));
        }
        send(cx, Vec::new());
        send(cx, Vec::new());
        let (draft, sent_after) =
            window.update(cx, |shell, _, cx| (shell.thread_input.read(cx).text(), shell.open_thread().map_or(0, |t| t.items().len()))).unwrap_or_default();
        snap(cx, "task-text-reply");
        println!("     the paragraph is {text:?}; the draft is {draft:?}");
        check(
            "the reply mark on a paragraph of the task's text quotes it above the draft and sends nothing",
            !text.is_empty() && draft == format!("> {text}\n\n") && sent_before == sent_after,
        );
        let _ = window.update(cx, |shell, _, cx| {
            shell.thread_input.update(cx, |i, cx| i.set_text("", cx));
            shell.task_file = crate::model::TaskFile::Plan;
            cx.notify();
        });
        key(cx, "cmd-\\");
        send(cx, Vec::new());
        send(cx, Vec::new());
        snap(cx, "task-page");
        let (wide, plan) = window
            .update(cx, |shell, _, cx| {
                let plan = shell.readers.borrow().iter().any(|(key, (field, _))| key.0 == crate::ui::DOC_READERS && field.read(cx).text() == "Decisions made");
                (shell.task_has_page(), plan)
            })
            .unwrap_or_default();
        // The reply left the keyboard in the message box, where Escape first leaves the field.
        let _ = window.update(cx, |_, window, cx| window.blur(cx));
        key(cx, "escape");
        send(cx, Vec::new());
        let back = window.update(cx, |shell, _, _| !shell.task_wide && shell.task.is_some()).unwrap_or(false);
        println!("     wide {wide}, the plan drawn {plan}, back with the task open {back}");
        check("the list button hides the Tasks board for the open task's file, and Escape brings the board back with the task open", wide && plan && back);
        let _ = window.update(cx, |shell, _, cx| {
            shell.task_file = crate::model::TaskFile::Task;
            cx.notify();
        });
        send(cx, Vec::new());
    }
    // Words selected with a drag in an agent's message: Return quotes exactly them above the
    // draft, which keeps its own text, and the composer takes the keyboard.
    {
        let _ = window.update(cx, |shell, _, cx| {
            if let Some(key) = shell.task.clone() {
                let items = vec![acp::Item::You("Why five?".into()), acp::Item::Agent("Retry five times, then stop.".into())];
                shell.threads.insert(key.clone(), acp::Thread::shown(items, acp::State::Waiting));
                shell.open_task_talk(&key.0, &key.1, cx);
            }
            shell.thread_input.update(cx, |i, cx| i.set_text("old draft", cx));
            shell.toast = None;
            cx.notify();
        });
        let place = |cx: &mut gpui::AsyncApp| {
            window
                .update(cx, |shell, _, cx| {
                    shell.readers.borrow().values().find_map(|(field, _)| field.read(cx).drawn().filter(|(_, text)| text.contains("Retry five times")).map(|(bounds, _)| bounds))
                })
                .ok()
                .flatten()
        };
        // Drawn means in view: above the composer, at the end of the panel's conversation.
        let shown = draw_until(any, cx, "the agent's message drawn in the open task", |cx| {
            place(cx).is_some_and(|b| b.top() > px(100.) && b.bottom() < px(820.))
        })
        .await;
        // The panel settles over a few frames (the jump arrows take their row): the drag needs
        // the place the message keeps.
        let mut bounds = place(cx).unwrap_or_default();
        for _ in 0..20 {
            cx.background_executor().timer(std::time::Duration::from_millis(100)).await;
            send(cx, Vec::new());
            let now = place(cx).unwrap_or_default();
            if now == bounds {
                break;
            }
            bounds = now;
        }
        let y = bounds.top() + px(10.);
        let at = |x: f32| point(bounds.left() + px(x), y);
        let modifiers = Modifiers::default();
        send(
            cx,
            vec![
                PlatformInput::MouseMove(MouseMoveEvent { position: at(2.), pressed_button: None, modifiers }),
                PlatformInput::MouseDown(MouseDownEvent { button: MouseButton::Left, position: at(2.), modifiers, click_count: 1, first_mouse: false }),
                PlatformInput::MouseMove(MouseMoveEvent { position: at(60.), pressed_button: Some(MouseButton::Left), modifiers }),
                PlatformInput::MouseMove(MouseMoveEvent { position: at(120.), pressed_button: Some(MouseButton::Left), modifiers }),
                PlatformInput::MouseUp(MouseUpEvent { button: MouseButton::Left, position: at(120.), modifiers, click_count: 1 }),
            ],
        );
        send(cx, Vec::new());
        let picked = window
            .update(cx, |shell, _, cx| shell.passage.and_then(|k| shell.readers.borrow().get(&k).map(|(f, _)| f.read(cx).selected())))
            .ok()
            .flatten()
            .unwrap_or_default();
        snap(cx, "reply-selection");
        key(cx, "enter");
        send(cx, Vec::new());
        send(cx, Vec::new());
        let (draft, kept) = window.update(cx, |shell, _, cx| (shell.thread_input.read(cx).text(), shell.passage.is_some())).unwrap_or_default();
        snap(cx, "reply-quoted");
        println!("     the drag picked {picked:?}; the draft is {draft:?}");
        check(
            "Return on words selected in an agent's message quotes them above the draft",
            shown && picked.len() >= 4 && "Retry five times, then stop.".contains(picked.as_str()) && draft == format!("old draft\n\n> {picked}\n\n") && !kept,
        );
        // Sent from the composer the quote went to: it is said once, in this task's conversation
        // and in no project's or fork's.
        key(cx, "enter");
        send(cx, Vec::new());
        let quote = format!("> {picked}");
        let (here, elsewhere, left) = window
            .update(cx, |shell, _, cx| {
                let said = |t: &Arc<acp::Thread>| t.items().iter().filter(|i| matches!(i, acp::Item::You(text) if text.contains(&quote))).count();
                let here = shell.task.as_ref().and_then(|k| shell.threads.get(k)).map(said).unwrap_or(0);
                let own = shell.task.clone();
                let elsewhere: usize = shell.threads.iter().filter(|(k, _)| Some(*k) != own.as_ref()).map(|(_, t)| said(t)).sum::<usize>()
                    + shell.project_threads.values().map(said).sum::<usize>()
                    + shell.fork_threads.values().map(said).sum::<usize>();
                (here, elsewhere, shell.thread_input.read(cx).text())
            })
            .unwrap_or_default();
        check("a quoted reply is sent once, to the conversation its words were selected in", !picked.is_empty() && here == 1 && elsewhere == 0 && left.is_empty());
        // A drag that leaves one block of an answer goes on into the blocks under it.
        let _ = window.update(cx, |shell, _, cx| {
            if let Some(key) = shell.task.clone() {
                let items = vec![acp::Item::You("And then?".into()), acp::Item::Agent("Span first words.\n\n## Span heading\n\nSpan last words.".into())];
                shell.threads.insert(key.clone(), acp::Thread::shown(items, acp::State::Waiting));
            }
            cx.notify();
        });
        let part = |cx: &mut gpui::AsyncApp, words: &'static str| {
            window
                .update(cx, |shell, _, cx| shell.readers.borrow().values().find_map(|(f, _)| f.read(cx).drawn().filter(|(_, text)| text.contains(words)).map(|(b, _)| b)))
                .ok()
                .flatten()
        };
        draw_until(any, cx, "the answer of several blocks drawn", |cx| part(cx, "Span first").is_some() && part(cx, "Span last").is_some()).await;
        for _ in 0..10 {
            cx.background_executor().timer(std::time::Duration::from_millis(100)).await;
            send(cx, Vec::new());
        }
        let (first, last) = (part(cx, "Span first").unwrap_or_default(), part(cx, "Span last").unwrap_or_default());
        let from = point(first.left() + px(2.), first.top() + px(8.));
        let to = point(last.left() + px(60.), last.top() + px(8.));
        let modifiers = Modifiers::default();
        send(
            cx,
            vec![
                PlatformInput::MouseMove(MouseMoveEvent { position: from, pressed_button: None, modifiers }),
                PlatformInput::MouseDown(MouseDownEvent { button: MouseButton::Left, position: from, modifiers, click_count: 1, first_mouse: false }),
                PlatformInput::MouseMove(MouseMoveEvent { position: point(from.x + px(30.), from.y), pressed_button: Some(MouseButton::Left), modifiers }),
                PlatformInput::MouseMove(MouseMoveEvent { position: to, pressed_button: Some(MouseButton::Left), modifiers }),
                PlatformInput::MouseUp(MouseUpEvent { button: MouseButton::Left, position: to, modifiers, click_count: 1 }),
            ],
        );
        send(cx, Vec::new());
        let held: Vec<String> = window
            .update(cx, |shell, _, cx| shell.readers.borrow().values().map(|(f, _)| f.read(cx).selected()).filter(|t| t.contains("Span") || t.starts_with("Sp")).collect())
            .unwrap_or_default();
        snap(cx, "selection-over-blocks");
        println!("     the drag over blocks holds {held:?}");
        let all = held.join("|");
        check(
            "a drag out of one block of an answer selects on into the blocks under it",
            first != last && held.len() >= 2 && all.contains("Span first words.") && all.contains("Span heading") && !all.contains("Span last words."),
        );
        // A press anywhere in a reader ends it.
        send(
            cx,
            vec![
                PlatformInput::MouseDown(MouseDownEvent { button: MouseButton::Left, position: from, modifiers, click_count: 1, first_mouse: false }),
                PlatformInput::MouseUp(MouseUpEvent { button: MouseButton::Left, position: from, modifiers, click_count: 1 }),
            ],
        );
        send(cx, Vec::new());
        let left = window.update(cx, |shell, _, cx| shell.readers.borrow().values().filter(|(f, _)| f.read(cx).has_selection()).count()).unwrap_or(9);
        check("a press ends a selection that ran over several blocks", left == 0);
        // Control-] and Control-[ step through the Tasks views, round the five.
        let _ = window.update(cx, |shell, _, _| shell.task_group = model::TaskGroup::State);
        key(cx, "ctrl-]");
        let next = window.update(cx, |shell, _, _| shell.task_group).ok();
        key(cx, "ctrl-[");
        key(cx, "ctrl-[");
        let round = window.update(cx, |shell, _, _| shell.task_group).ok();
        let _ = window.update(cx, |shell, _, cx| {
            shell.task_group = model::TaskGroup::State;
            cx.notify();
        });
        check("Control-] and Control-[ step through the Tasks views", next == Some(model::TaskGroup::Project) && round == Some(model::TaskGroup::Screens));
        let _ = window.update(cx, |shell, _, cx| {
            if let Some(key) = shell.task.clone() {
                shell.threads.remove(&key);
            }
            shell.thread_input.update(cx, |i, cx| i.set_text("", cx));
            cx.notify();
        });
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
        draw_until(any, cx, "the answer field draws the reply", |cx| {
            window.update(cx, |shell, _, cx| !shell.answer_input.read(cx).text().is_empty()).unwrap_or(false)
        })
        .await;
        let held = window.update(cx, |shell, _, cx| shell.answer_input.read(cx).text()).unwrap_or_default();
        check("a reply of several lines becomes the answer without stopping the window", !held.is_empty());
        // An agent's message is only its message: a task that waits for an answer adds no button
        // of the app's own under it, so the row is as tall as in a task that does not wait.
        let staged = window
            .update(cx, |shell, _, cx| {
                shell.answer_input.update(cx, |i, cx| i.set_text("", cx));
                let key = shell.task.clone()?;
                let said = vec![acp::Item::You("What is B?".into()), acp::Item::Agent("I will read the task first.".into())];
                let thread = acp::Thread::shown(said, acp::State::Waiting);
                let was = shell.threads.insert(key.clone(), thread.clone());
                cx.notify();
                Some((key, (thread.key(), 1), was))
            })
            .ok()
            .flatten();
        if let Some((key, row, was)) = staged {
            let set = |cx: &mut gpui::AsyncApp, state: model::TaskState| {
                let _ = window.update(cx, |shell, _, cx| {
                    shell.shared().update(|w| {
                        let task = w.projects.iter_mut().find(|p| p.name == key.0).and_then(|p| p.tasks.iter_mut().find(|t| t.id == key.1));
                        if let Some(t) = task {
                            t.state = state;
                        }
                    });
                    shell.talk_heights.borrow_mut().remove(&row);
                    cx.notify();
                });
            };
            let mut tall = Vec::new();
            for state in [model::TaskState::Blocked, model::TaskState::InProgress, model::TaskState::Blocked] {
                set(cx, state);
                draw_until(any, cx, "the agent's message is measured", |cx| {
                    window.update(cx, |shell, _, _| shell.talk_heights.borrow().contains_key(&row)).unwrap_or(false)
                })
                .await;
                tall.push(window.update(cx, |shell, _, _| shell.talk_heights.borrow().get(&row).map(|h| h.2)).ok().flatten());
            }
            println!("     the message's height, blocked, in progress, blocked: {tall:?}");
            check("a blocked task adds no answer button under its agent's message", tall[0].is_some() && tall[0] == tall[1] && tall[2] == tall[1]);
            // An answer the agent offers itself has its button, which fills the answer field. A
            // conversation that names no question is not sent before the person reads it.
            let offered = vec![acp::Item::You("Which one?".into()), acp::Item::Agent("I read it.\n\n```actions\nanswer Pick B.\n```".into())];
            let _ = window.update(cx, |shell, _, cx| {
                shell.threads.insert(key.clone(), acp::Thread::shown(offered, acp::State::Waiting));
                cx.notify();
            });
            press_drawn(cx, "offer answer").await;
            let filled = window.update(cx, |shell, _, cx| shell.answer_input.read(cx).text()).unwrap_or_default();
            check("an answer the agent offers still fills the answer field", filled == "Pick B.");
            let _ = window.update(cx, |shell, _, cx| shell.answer_input.update(cx, |i, cx| i.set_text("", cx)));
            // Use recommendations picks the recommended choices of the questions left open, keeps
            // what the person picked, and sends nothing.
            let asks = "```ask\nWhich store?\n- Postgres (recommended)\n- Redis\nWhich checks?\n- [ ] Lint (Recommended)\n- [ ] Tests (recommended)\n- [ ] Load\nRun it now?\n- Yes (recommended)\n- No\nWhat should the title say?\n```";
            let asking = acp::Thread::shown(vec![acp::Item::You("Plan it.".into()), acp::Item::Agent(asks.into())], acp::State::Waiting);
            let answers = |cx: &mut gpui::AsyncApp| -> Vec<(String, Vec<String>)> {
                window
                    .update(cx, |shell, _, cx| shell.ask_answers(&shell.live_asks(&asking), cx).into_iter().map(|a| (a.question, a.picks)).collect())
                    .unwrap_or_default()
            };
            let _ = crate::controls::take_places("ask recommended ");
            let _ = window.update(cx, |shell, _, cx| {
                shell.threads.insert(key.clone(), asking.clone());
                cx.notify();
            });
            let shown = drawn_box(any, cx, "ask recommendations").await.is_some();
            // Each by its question's place in the message and its own place in the question.
            let mut marks: Vec<String> = crate::controls::take_places("ask recommended ").into_iter().map(|(at, _)| at).collect();
            marks.sort();
            check("the recommended choices have their mark, and the others have none", marks == ["0 0", "1000 0", "1000 1", "2000 0"]);
            let none = answers(cx).is_empty();
            // The person answers one question against the recommendation first.
            let _ = window.update(cx, |shell, _, cx| shell.pick_ask((asking.key(), 1, 2000), 1, 2, false, cx));
            let _ = window.update(cx, |shell, _, cx| {
                shell.scroll("task-body").handle.scroll_to_bottom();
                cx.notify();
            });
            press_drawn(cx, "ask recommendations").await;
            let picked = |q: &str, picks: &[&str]| (q.to_string(), picks.iter().map(|p| p.to_string()).collect::<Vec<_>>());
            let expected = [picked("Which store?", &["Postgres"]), picked("Which checks?", &["Lint", "Tests"]), picked("Run it now?", &["No"])];
            let filled = answers(cx);
            check("Use recommendations fills only the questions left open", shown && none && filled == expected);
            if filled != expected {
                println!("      shown {shown}, none before {none}, filled {filled:?}");
            }
            check("Use recommendations sends nothing", asking.items().len() == 2);
            let left = window.update(cx, |shell, _, cx| shell.recommendations_left(&shell.live_asks(&asking), cx).len()).unwrap_or(9);
            press_drawn(cx, "ask recommendations").await;
            check("the button stays, and presses nothing once every recommended question has an answer", left == 0 && answers(cx) == expected);
            let why = drawn_box(any, cx, "tip Every question with a recommendation has an answer.").await.is_some();
            check("the button that presses nothing says why", why);
            let _ = window.update(cx, |shell, _, cx| {
                _ = match was {
                    Some(thread) => shell.threads.insert(key.clone(), thread),
                    None => shell.threads.remove(&key),
                };
                cx.notify();
            });
        } else {
            check("a blocked task is open", false);
        }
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
        brief::write(&dir, &state, &saved.to_string_lossy(), "abc-", &mut brief::Wrote::new());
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
        let asked = "⚠ **co:op could not rebuild this project's box.**\n\nThe reason is in the agent log\\. Fix it, then build it\\.\n\nRun this in this project, on the host:\n\n```\ncoop build --egress filtered\n```";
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
            let empty = s.create_inputs[0].read(cx).content.is_empty() && s.create_project.as_deref() == Some("atlas-api");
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
    // Discard draft on a form with a title asks first and keeps the draft; Discard then deletes it.
    // An empty form goes at once, and a draft card's × asks the same question.
    let asked = window
        .update(cx, |s, window, cx| {
            s.start_task(window, cx);
            s.create_inputs[0].update(cx, |i, cx| i.set_text("Asked before it goes", cx));
            s.ask_discard_create(cx);
            let kept = s.creating && s.discard_asking && s.create_inputs[0].read(cx).text() == "Asked before it goes";
            s.keep_draft(cx);
            s.hide_create(cx);
            let Some(at) = s.draft_cards(cx).iter().find(|d| d.title == "Asked before it goes").map(|d| d.at) else { return false };
            s.ask_discard_draft(at, cx);
            let card_kept = s.draft_asking == Some(at) && s.draft_cards(cx).iter().any(|d| d.title == "Asked before it goes");
            s.discard_draft(at, cx);
            let gone = !s.draft_cards(cx).iter().any(|d| d.title == "Asked before it goes");
            s.start_task(window, cx);
            s.ask_discard_create(cx);
            kept && card_kept && gone && !s.creating && !s.discard_asking && s.draft_asking.is_none()
        })
        .unwrap_or(false);
    check("discarding a typed draft asks first and an empty one goes at once", asked);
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
    // The chips are one Tab stop: Shift-Tab reaches the row, End its last chip.
    key(cx, "shift-tab");
    send(cx, vec![]);
    key(cx, "end");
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
    // A menu of 40 projects scrolls its rows under its filter field, which stays where it was.
    let had = window
        .update(cx, |s, window, cx| {
            let had = s.shared().world.lock().map(|w| w.projects.len()).unwrap_or(0);
            s.shared().update(|w| {
                for i in (had..40).filter(|_| had > 0) {
                    let mut p = w.projects[i % had].clone();
                    (p.name, p.path) = (format!("{}-{i}", p.name), format!("{}-{i}", p.path));
                    w.projects.push(p);
                }
            });
            s.shut_run_menu(cx);
            s.start_task(window, cx);
            s.toggle_filter_menu("create-project", window, cx);
            had
        })
        .unwrap_or(0);
    let any: gpui::AnyWindowHandle = window.into();
    let filter = drawn_at(any, cx, "project menu filter").await;
    if let Some(at) = filter {
        send(
            cx,
            vec![PlatformInput::Scroll(gpui::ScrollEvent {
                position: point(at.x, at.y + px(150.)),
                delta: gpui::ScrollDelta::Pixels(point(px(0.), px(-400.))),
                modifiers: Modifiers::default(),
                touch_phase: gpui::TouchPhase::Moved,
                source: Default::default(),
            })],
        );
    }
    let after = drawn_at(any, cx, "project menu filter").await;
    let scrolled = crate::pieces::menu_scrolled_by("create-project-rows");
    let _ = window.update(cx, |s, _, cx| {
        s.shut_run_menu(cx);
        s.discard_create(cx);
        s.shared().update(|w| w.projects.truncate(had));
    });
    send(cx, vec![]);
    check(
        "a long menu scrolls its rows under a filter field that stays in view",
        filter.is_some() && after == filter && scrolled > 100.,
    );
    // A task just filed that is not listed after the wait: its panel stays and says so, with a
    // button to the board. One that is listed opens.
    let any: gpui::AnyWindowHandle = window.into();
    let _ = window.update(cx, |s, _, cx| {
        s.close_task(cx);
        s.go(Page::Tasks, cx);
        s.open_when_listed = Some(("atlas-api".into(), "not-listed-yet".into(), model::now() - ui::OPEN_LISTED_WAIT - 1.));
        s.opening_late = false;
    });
    let late = draw_until(any, cx, "the opening panel says the task is not listed", |cx| {
        window.update(cx, |s, _, _| s.opening_late && s.open_when_listed.is_some()).unwrap_or(false)
    })
    .await;
    let listed = window
        .update(cx, |s, _, _| {
            let w = s.shared().world.lock().unwrap();
            w.project("atlas-api").and_then(|p| p.tasks.first()).map(|t| (t.path.clone(), t.id.clone()))
        })
        .ok()
        .flatten();
    let opened = match listed {
        Some((path, id)) => {
            let _ = window.update(cx, |s, _, _| {
                s.open_when_listed = Some(("atlas-api".into(), format!("{path}/task.md"), model::now()));
                s.opening_late = false;
            });
            draw_until(any, cx, "a listed task opens", |cx| {
                window
                    .update(cx, |s, _, _| s.open_when_listed.is_none() && s.task.as_ref().is_some_and(|(_, open)| *open == id))
                    .unwrap_or(false)
            })
            .await
        }
        None => false,
    };
    let _ = window.update(cx, |s, _, cx| s.close_task(cx));
    check("a filed task not listed after the wait keeps its panel with a notice; a listed one opens", late && opened);
    // The form's main button follows what is written: it investigates until all three are.
    let follows = window
        .update(cx, |s, window, cx| {
            s.set_scope(Some("atlas-api".into()), None, cx);
            s.start_task(window, cx);
            s.create_inputs[0].update(cx, |i, cx| i.set_text("Investigated for the queue", cx));
            let bare = s.investigates_by_default(cx);
            s.create_inputs[1].update(cx, |i, cx| i.set_text("Written by hand.", cx));
            let partly = s.investigates_by_default(cx);
            for input in &s.create_inputs[2..4] {
                input.update(cx, |i, cx| i.set_text("Written by hand.", cx));
            }
            let written = !s.investigates_by_default(cx);
            for input in &s.create_inputs[1..4] {
                input.update(cx, |i, cx| i.set_text("", cx));
            }
            bare && partly && written
        })
        .unwrap_or(false);
    check("the form investigates a task until its context, acceptance and approach are written", follows);
    // The main button names the agent while one will run, so writing the details shortens it to
    // "Create task". Details opens with a press, and the next form opens it the same way.
    let create_w = |cx: &mut gpui::AsyncApp| {
        let _ = crate::controls::take_place("create go");
        draw(cx);
        crate::controls::take_place("create go").map(|b| b.size.width)
    };
    let bare = create_w(cx);
    let _ = window.update(cx, |s, _, cx| {
        for input in &s.create_inputs[1..4] {
            input.update(cx, |i, cx| i.set_text("Written by hand.", cx));
        }
    });
    let written = create_w(cx);
    check("the form's main button names an agent only while one will run", bare.is_some() && written.is_some() && bare > written);
    let _ = window.update(cx, |s, _, cx| {
        for input in &s.create_inputs[1..4] {
            input.update(cx, |i, cx| i.set_text("", cx));
        }
    });
    let _ = crate::controls::take_place("create details");
    draw(cx);
    match crate::controls::take_place("create details").map(|b| b.center()) {
        Some(at) => click(cx, f32::from(at.x), f32::from(at.y)),
        None => println!("      the form's Details was not drawn"),
    }
    let kept = window
        .update(cx, |s, window, cx| {
            let opened = s.create_details;
            let title = s.create_inputs[0].read(cx).text();
            s.discard_create(cx);
            s.start_task(window, cx);
            let kept = s.create_details;
            s.create_details = false;
            s.create_inputs[0].update(cx, |i, cx| i.set_text(&title, cx));
            opened && kept
        })
        .unwrap_or(false);
    check("the New task form's Details opens with a press and stays open on the next form", kept);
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
                s.create_inputs[0].update(cx, |i, cx| i.set_text(title, cx));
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
    // The subtasks are under the form's Details, opened for these checks.
    let _ = window.update(cx, |s, window, cx| {
        s.start_task(window, cx);
        s.create_details = true;
        s.subtask_input.update(cx, |i, cx| i.set_text("First step", cx));
        let focus = gpui::Focusable::focus_handle(s.subtask_input.read(cx), cx);
        window.focus(&focus, cx);
    });
    send(cx, vec![]);
    key(cx, "tab");
    let stayed = window
        .update(cx, |s, window, cx| {
            let added = s.create_subtasks == ["First step"] && s.subtask_input.read(cx).content.is_empty();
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
    // The row under a typed subtask is a Tab stop: Return on it adds the subtask and goes back
    // to the field, as a click does. Tab in the field adds instead, so it is reached from below.
    let _ = window.update(cx, |s, window, cx| {
        s.start_task(window, cx);
        s.subtask_input.update(cx, |i, cx| i.set_text("Next step", cx));
        let focus = gpui::Focusable::focus_handle(s.label_input.read(cx), cx);
        window.focus(&focus, cx);
    });
    send(cx, vec![]);
    let reached = tab_to(cx, "shift-tab", "SubtaskNext");
    key(cx, "enter");
    let added = window
        .update(cx, |s, window, cx| {
            let ok = s.create_subtasks == ["Next step"]
                && s.subtask_input.read(cx).content.is_empty()
                && gpui::Focusable::focus_handle(s.subtask_input.read(cx), cx).is_focused(window);
            s.discard_create(cx);
            s.create_details = false;
            ok
        })
        .unwrap_or(false);
    check("Shift-Tab reaches Add a subtask, and Return adds the typed one and returns to the field", reached && added);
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
    press_drawn(cx, "draft discard Throwaway draft").await;
    // It asks in the shared confirm card with Cancel focused: Return keeps the draft, Escape
    // closes the question, and only the card's Discard draft removes it.
    let asking = |window: &gpui::WindowHandle<ui::Shell>, cx: &mut gpui::AsyncApp| {
        window
            .update(cx, |s, w, cx| s.draft_asking.is_some() && s.confirm_focus.is_focused(w) && s.draft_cards(cx).iter().any(|d| d.title == "Throwaway draft"))
            .unwrap_or(false)
    };
    send(cx, vec![]);
    let asked = asking(&window, cx);
    key(cx, "enter");
    let kept = window.update(cx, |s, _, cx| s.draft_asking.is_none() && s.draft_cards(cx).iter().any(|d| d.title == "Throwaway draft")).unwrap_or(false);
    check("a draft card's × asks in the confirm card with Cancel focused, and Return keeps the draft", drafted && asked && kept);
    press_drawn(cx, "draft discard Throwaway draft").await;
    send(cx, vec![]);
    let again = asking(&window, cx);
    key(cx, "escape");
    let escaped = window.update(cx, |s, _, cx| s.draft_asking.is_none() && s.draft_cards(cx).iter().any(|d| d.title == "Throwaway draft")).unwrap_or(false);
    press_drawn(cx, "draft discard Throwaway draft").await;
    let gone = press_drawn(cx, "draft discard go").await
        && window.update(cx, |s, _, cx| s.draft_asking.is_none() && !s.draft_cards(cx).iter().any(|d| d.title == "Throwaway draft")).unwrap_or(false);
    check("Escape closes a draft's discard question, and its Discard draft removes that draft", again && escaped && gone);


    // Review: an unpushed commit sits under its branch row, and the row's arrow folds them.
    // Push all above emptied atlas-api's branch, and the simulation's loop commits to it again
    // only on its own timer, so the check gives the branch the commit it reads.
    let _ = window.update(cx, |s, _, cx| {
        s.shared().update(|w| {
            if let Some(b) = w.projects.iter_mut().find(|p| p.name == "atlas-api").and_then(|p| p.branch.as_mut())
                && b.ahead.is_empty()
            {
                let (sha, subject) = ("5e1f7c0a9b3d2e4f6a8c0b1d3e5f7a9c0b2d4e6f".into(), "Log the retry count on each attempt".into());
                b.ahead.push(model::Ahead { sha, subject, signed: true, at: std::time::SystemTime::now() });
            }
        });
        s.set_scope(None, None, cx);
        s.go(Page::Review, cx);
    });
    let (commit_row, fold) = ("review commit atlas-api 0", "review fold atlas-api");
    send(cx, vec![]);
    snap(cx, "review-unpushed");
    // Pressed where the list draws them, whatever sits above.
    press_drawn(cx, commit_row).await;
    let opened = window
        .update(cx, |s, _, _| {
            matches!(&s.landing, Some(ui::Landing::Commit { project, .. }) if project == "atlas-api") && s.commit_from.as_deref() == Some("atlas-api")
        })
        .unwrap_or(false);
    press_drawn(cx, fold).await;
    let folded = window.update(cx, |s, _, _| s.branch_rows.get("atlas-api") == Some(&0)).unwrap_or(false);
    press_drawn(cx, fold).await;
    let shown = window.update(cx, |s, _, _| !s.branch_rows.contains_key("atlas-api")).unwrap_or(false);
    check("an unpushed commit opens from under its branch row, and the row's arrow folds and shows them", opened && folded && shown);
    // The undo button at the end of the branch's row takes back its newest commit, a fresh one put
    // on top here, so the commit opened above stays.
    hold(cx, true);
    let fresh = "7a0c1e2f3d4b5a6978877665544332211009988a";
    let _ = window.update(cx, |s, _, cx| {
        s.shared().update(|w| {
            if let Some(b) = w.projects.iter_mut().find(|p| p.name == "atlas-api").and_then(|p| p.branch.as_mut()) {
                b.ahead.insert(0, model::Ahead { sha: fresh.into(), subject: "Try a shorter retry delay".into(), signed: true, at: std::time::SystemTime::now() });
            }
        });
        cx.notify();
    });
    send(cx, vec![]);
    let pressed = press_drawn(cx, "review undo atlas-api").await;
    let undone = window
        .update(cx, |s, _, _| {
            let w = s.shared().world.lock().unwrap_or_else(|e| e.into_inner());
            w.project("atlas-api").and_then(|p| p.branch.as_ref()).is_some_and(|b| b.ahead.first().is_some_and(|c| c.sha != fresh))
        })
        .unwrap_or(false);
    hold(cx, false);
    check("the undo button at the end of a branch's row takes back its newest commit", pressed && undone);
    // A search that finds nothing offers Clear search, which empties the field.
    let _ = window.update(cx, |s, _, cx| s.review_search.update(cx, |i, cx| i.set_text("zzzzqq", cx)));
    press_drawn(cx, "review clear search").await;
    let cleared = window.update(cx, |s, _, cx| s.review_search.read(cx).content.is_empty()).unwrap_or(false);
    check("Clear search under a Review search that matches nothing empties the search", cleared);
    // At the smallest window a Review list row's second line keeps its counts, its Unsigned mark and
    // a project's name apart, and the name keeps its first letters: one of dispatch's commits, made
    // the branch's one unsigned commit (its shipped row shows too), then a commit shipped in atlas-api.
    let was = window.update(cx, |_, window, _| window.viewport_size()).ok();
    let (kept, staged) = window
        .update(cx, |s, window, cx| {
            let (mut kept, mut staged) = (None, String::new());
            s.shared().update(|w| {
                let Some(c) = w.shipped.iter().chain(&w.history).find(|c| c.project == "dispatch").cloned() else { return };
                if let Some(b) = w.projects.iter_mut().find(|p| p.name == "dispatch").and_then(|p| p.branch.as_mut()) {
                    kept = Some(b.clone());
                    b.signing = model::Signing::Always;
                    b.ahead = vec![model::Ahead { sha: c.sha.clone(), subject: c.subject.clone(), signed: false, at: std::time::SystemTime::now() }];
                    staged = c.subject;
                }
            });
            window.resize(gpui::size(px(1180.), px(720.)));
            cx.notify();
            (kept, staged)
        })
        .unwrap_or_default();
    cx.background_executor().timer(Duration::from_millis(300)).await;
    let mut seen = (0, 0, true);
    for query in [staged.as_str(), "Return 404"] {
        let _ = window.update(cx, |s, _, cx| s.review_search.update(cx, |i, cx| i.set_text(query, cx)));
        let _ = crate::controls::take_places("");
        for _ in 0..4 {
            let _ = cx.update_window(any, |_, window, cx| window.draw(cx).clear(cx));
        }
        let places = crate::controls::take_places("");
        let at = |key: &str| places.iter().find(|(k, _)| k == key).map(|(_, b)| *b);
        for (key, meta) in places.iter().filter_map(|(k, b)| k.strip_suffix(" meta").map(|id| (id, *b))) {
            let Some(end) = at(&format!("{key} end")) else { continue };
            seen.2 &= meta.right() <= end.left();
            if let Some(sign) = at(&format!("{key} sign")) {
                seen.0 += 1;
                seen.2 &= sign.left() >= meta.right() && sign.right() <= end.right();
            }
            if let Some(name) = at(&format!("{key} name")) {
                seen.1 += 1;
                seen.2 &= name.size.width >= px(39.);
            }
        }
    }
    let _ = window.update(cx, |s, window, cx| {
        s.review_search.update(cx, |i, cx| i.set_text("", cx));
        if let Some(branch) = kept {
            s.shared().update(|w| {
                if let Some(p) = w.projects.iter_mut().find(|p| p.name == "dispatch") {
                    p.branch = Some(branch);
                }
            });
        }
        if let Some(size) = was {
            window.resize(size);
        }
    });
    cx.background_executor().timer(Duration::from_millis(300)).await;
    if seen.0 == 0 || seen.1 == 0 || !seen.2 {
        println!("     rows with a sign mark {}, with a name {}, apart {}", seen.0, seen.1, seen.2);
    }
    check("a Review list row at the smallest window keeps its Unsigned mark, counts and project name apart", seen.0 > 0 && seen.1 > 0 && seen.2);
    // The pull request panel closes from the one close at its top right, while it is prepared too.
    let landed = window.update(cx, |s, _, cx| {
        let landed = s.landing.clone();
        // The quota fork has merged by now; csv-export is still open.
        s.open_fork("ledger", "csv-export", cx);
        s.stage_pr_preview(cx);
        landed
    });
    // The fork's review is read first; the panel draws once it is.
    let staged = draw_until(any, cx, "the pull request panel", |cx| window.update(cx, |s, _, _| s.pull_request.is_some()).unwrap_or(false)).await;
    press_drawn(cx, "pr close").await;
    let closed = window.update(cx, |s, _, _| s.pull_request.is_none()).unwrap_or(false);
    check("the pull request panel's close at the top right closes it while the preview is prepared", staged && closed);
    // A fork whose agent has said nothing about the person's users shows no notice for it. The
    // question goes to the fork's conversation, which opens.
    let _ = window.update(cx, |s, _, cx| s.open_fork("ledger", "csv-export", cx));
    let _ = crate::controls::take_place("ask for users");
    send(cx, vec![]);
    send(cx, vec![]);
    check("a fork whose agent said nothing about its users shows no notice that asks for it", crate::controls::take_place("ask for users").is_none());
    let _ = window.update(cx, |s, _, cx| s.ask_for_users("ledger", "csv-export", cx));
    let asked = window
        .update(cx, |s, _, _| s.tab == ui::Tab::Activity && s.fork_threads.contains_key(&("ledger".to_string(), "csv-export".to_string())))
        .unwrap_or(false);
    check("asking what changes for the users sends the question to the fork's conversation and opens it", asked);
    // Its answer then leads the Summary in place of the notice, with no restart.
    let _ = window.update(cx, |s, _, cx| {
        s.tab = ui::Tab::Summary;
        cx.notify();
    });
    let _ = crate::controls::take_place("ask for users");
    send(cx, vec![]);
    send(cx, vec![]);
    let given = window
        .update(cx, |s, _, _| {
            matches!(s.users_answer("ledger", "csv-export"), Some(crate::model::UsersAnswer::Given { ref for_users, .. }) if !for_users.is_empty())
        })
        .unwrap_or(false);
    check("the agent's answer shows on the fork's Summary in place of the Ask notice", given && crate::controls::take_place("ask for users").is_none());
    // The previous arrow beside the viewed count, from the first file, goes round to the last
    // unviewed one, further down the diff.
    let _ = window.update(cx, |s, _, cx| {
        // The quota fork has merged by now; csv-export is still open.
        s.open_fork("ledger", "csv-export", cx);
        s.tab = ui::Tab::Files;
        cx.notify();
    });
    let read = draw_until(any, cx, "the fork's changed files", |cx| window.update(cx, |s, _, _| s.open_files().len() > 1).unwrap_or(false)).await;
    let top = |cx: &mut gpui::AsyncApp| window.update(cx, |s, _, _| s.diff_top.get().unwrap_or_default()).unwrap_or_default();
    let from = top(cx);
    let pressed = press_drawn(cx, "diff previous unviewed").await;
    send(cx, vec![]);
    check("the previous unviewed arrow goes round from the first file to the last one", read && pressed && from == 0 && top(cx) > 0);
    // The commit opened above stays open for the diff checks below.
    if let Ok(Some(ui::Landing::Commit { project, sha })) = landed {
        let _ = window.update(cx, |s, _, cx| s.open_commit(&project, &sha, cx));
        send(cx, vec![]);
    }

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
    // Shift with Down selects the next line too; Return comments on both, and the selection ends.
    let _ = window.update(cx, |s, window, cx| {
        window.focus(&s.diff_focus, cx);
        cx.notify();
    });
    send(cx, vec![]);
    key(cx, "shift-down");
    send(cx, vec![]);
    let chosen = window.update(cx, |s, _, _| (s.chosen_lines(), s.marked_rows())).ok();
    let grew = chosen.is_some_and(|(chosen, marked)| chosen.is_some_and(|(first, last)| last > first) && chosen == marked);
    key(cx, "down");
    send(cx, vec![]);
    let dropped = window.update(cx, |s, _, _| s.line_from.get().is_none() && s.marked_rows().is_none()).unwrap_or(false);
    key(cx, "shift-up");
    key(cx, "enter");
    send(cx, vec![]);
    let both = window
        .update(cx, |s, _, cx| {
            let on = s.composing.is_some() && s.compose_from.is_some() && s.line_from.get().is_none();
            s.cancel_comment(cx);
            on
        })
        .unwrap_or(false);
    check("Shift with an arrow selects lines of the diff, a plain arrow drops the selection, Return comments on the lines", grew && dropped && both);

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
    key(cx, "cmd-p");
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
    key(cx, "cmd-p");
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
    // All Projects has a conversation of its own: its key, draft and messages belong to no
    // project, an offer there must name its project, and a handoff is sent only on Send.
    {
        use crate::views::all_projects::KEY;
        let _ = window.update(cx, |s, _, cx| {
            s.set_scope(None, None, cx);
            s.switch_agent(None, cx);
            s.project_threads.remove(KEY);
            s.ask_agent(cx);
        });
        send(cx, vec![]);
        let opened = window.update(cx, |s, _, _| s.agent_open.as_deref() == Some(KEY) && s.project_threads.contains_key(KEY)).unwrap_or(false);
        let _ = window.update(cx, |s, _, cx| {
            s.show_simulated_all(cx);
            s.agent_input.update(cx, |i, cx| i.set_text("a draft about everything", cx));
        });
        send(cx, vec![]);
        snap(cx, "all-projects-agent");
        // Selecting a project puts its own conversation, or none, in the drawer; the draft waits.
        let _ = window.update(cx, |s, _, cx| s.set_scope(Some("ledger".into()), None, cx));
        send(cx, vec![]);
        let away = window.update(cx, |s, _, cx| s.agent_open.as_deref() != Some(KEY) && s.agent_input.read(cx).text() != "a draft about everything").unwrap_or(false);
        let before: usize = window
            .update(cx, |s, _, _| s.project_threads.iter().filter(|(p, _)| p.as_str() != KEY).map(|(_, t)| t.items().len()).sum())
            .unwrap_or(0);
        // With a project's conversation open, the key goes to the one about all of them.
        let _ = window.update(cx, |s, _, cx| {
            s.show_agent("ledger", cx);
            s.set_scope(None, None, cx);
            s.ask_agent(cx);
        });
        send(cx, vec![]);
        let back = window.update(cx, |s, _, cx| s.agent_open.as_deref() == Some(KEY) && s.agent_input.read(cx).text() == "a draft about everything").unwrap_or(false);
        // A restart: the draft and a queued message are written and read back under the
        // conversation's own key, and under no project's.
        let restarted = window
            .update(cx, |s, _, cx| {
                let to = crate::queue::To::Agent(KEY.into());
                let dir = s.project_threads.get(KEY).map(|t| t.spec.dir.clone()).unwrap_or_default();
                let id = s.queues.add(to.clone(), crate::queue::Queued { auto_forks: None, id: 0, text: "queued for all projects".into(), files: Vec::new(), dir: dir.clone() });
                // Closing the drawer puts the draft with the others, as closing the window does.
                s.switch_agent(None, cx);
                let text = s.drafts_text(cx);
                s.queues.remove(&to, id);
                s.drafts.remove(&to.key());
                s.read_drafts(&text);
                let lines: Vec<String> =
                    s.queues.lines().filter(|(_, line)| line.items.iter().any(|m| m.text == "queued for all projects")).map(|(to, _)| to.key()).collect();
                let drafts: Vec<String> = s.drafts.iter().filter(|(_, (text, _))| text == "a draft about everything").map(|(key, _)| key.clone()).collect();
                let kept_dir = s.queues.line(&to).and_then(|line| line.items.first().map(|m| m.dir == dir && !dir.is_empty())).unwrap_or(false);
                let ids: Vec<u64> = s.queues.line(&to).map(|line| line.items.iter().map(|m| m.id).collect()).unwrap_or_default();
                for id in ids {
                    s.queues.remove(&to, id);
                }
                s.show_agent(KEY, cx);
                lines == [to.key()] && drafts == [to.key()] && kept_dir && s.agent_input.read(cx).text() == "a draft about everything"
            })
            .unwrap_or(false);
        let _ = window.update(cx, |s, _, cx| s.send_agent(cx));
        send(cx, vec![]);
        let said_there = window
            .update(cx, |s, _, _| {
                let own = s.project_threads.get(KEY).is_some_and(|t| t.items().iter().any(|i| matches!(i, acp::Item::You(text) if text == "a draft about everything")));
                let others: usize = s.project_threads.iter().filter(|(p, _)| p.as_str() != KEY).map(|(_, t)| t.items().len()).sum();
                own && others == before
            })
            .unwrap_or(false);
        check("All Projects opens its own Super Agent; its draft and message stay out of every project's", opened && away && back && said_there);
        check("All Projects' draft and queued message come back under its own key after a restart", restarted);
        // Offers: one that names a project is live, one that names none is not, whatever task is open.
        let looks = window
            .update(cx, |s, _, cx| {
                // A task of one project is open: it must not become the offers' project.
                let first = s.shared().world.lock().unwrap().project("atlas-api").and_then(|p| p.tasks.iter().next().map(|t| t.id.clone())).unwrap_or_default();
                s.open_task("atlas-api", &first, cx);
                let Some(t) = s.project_threads.get(KEY).cloned() else { return Vec::new() };
                let dir = t.spec.dir.clone();
                // A fork the simulation still has, named with its project and without.
                let (of, fork) = s
                    .shared()
                    .world
                    .lock()
                    .unwrap()
                    .projects
                    .iter()
                    .find_map(|p| p.forks.first().map(|f| (p.name.clone(), f.name.clone())))
                    .unwrap_or_default();
                let (named, bare) = (format!("review {of}/{fork}"), format!("review {fork}"));
                [named.as_str(), "queue", "queue ledger", "task Fix it", "handoff ledger Look at the checks", "handoff nowhere Look", bare.as_str(), "stop-box ledger/box", "screens ledger/a b", "merge ledgers/x"]
                    .into_iter()
                    .map(|offer| {
                        let (kind, about) = offer.split_once(' ').unwrap_or((offer, ""));
                        s.offer_look(t.key(), &dir, kind, about, false).why_not.is_none()
                    })
                    .collect()
            })
            .unwrap_or_default();
        println!("     offers: {looks:?}");
        check("In All Projects an offer is live only when it names a project that takes part", looks == [true, false, true, false, true, false, false, false, false, false]);
        // A handoff: the preview sends nothing; a project left out since refuses; Send delivers once.
        let told = |cx: &mut gpui::AsyncApp| {
            window
                .update(cx, |s, _, _| {
                    s.project_threads.get("ledger").map_or(0, |t| t.items().iter().filter(|i| matches!(i, acp::Item::You(text) if text.contains("Look at the checks"))).count())
                })
                .unwrap_or(0)
        };
        let _ = window.update(cx, |s, _, cx| s.preview_handoff((9, 9, 9), "ledger Look at the checks", cx));
        send(cx, vec![]);
        snap(cx, "all-projects-handoff");
        let previewed = window.update(cx, |s, _, _| s.handoff.as_ref().is_some_and(|h| h.project == "ledger")).unwrap_or(false) && told(cx) == 0;
        let ledger = window
            .update(cx, |s, _, _| s.shared().world.lock().unwrap().project("ledger").map(|p| p.path.clone()).unwrap_or_default())
            .unwrap_or_default();
        let _ = window.update(cx, |s, _, cx| {
            s.all_toggle(&ledger, cx);
            s.send_handoff(cx);
        });
        send(cx, vec![]);
        let refused = window.update(cx, |s, _, _| s.handoff.as_ref().is_some_and(|h| h.error.is_some())).unwrap_or(false) && told(cx) == 0;
        let _ = window.update(cx, |s, _, cx| {
            s.all_toggle(&ledger, cx);
            s.cancel_handoff(cx);
            s.preview_handoff((9, 9, 9), "ledger Look at the checks", cx);
            s.send_handoff(cx);
        });
        send(cx, vec![]);
        let sent = window
            .update(cx, |s, _, _| {
                s.handoff.is_none() && s.offers_taken.contains_key(&(9, 9, 9)) && s.agent_open.as_deref() == Some("ledger")
            })
            .unwrap_or(false)
            && told(cx) == 1;
        println!("     handoff: previewed {previewed}, refused {refused}, sent {sent}");
        check("A handoff is sent only by Send, once, and not to a project that left the conversation", previewed && refused && sent);
        let _ = window.update(cx, |s, _, cx| {
            s.offers_taken.remove(&(9, 9, 9));
            s.project_threads.remove(KEY);
            s.switch_agent(None, cx);
            s.set_scope(None, None, cx);
            s.go(Page::Overview, cx);
        });
        send(cx, vec![]);
    }
    // Dictation, with a recognizer driven by hand: the transcript goes in once, where the
    // caret is, and only into the conversation it was started in.
    {
        use crate::voice::{Fake, Heard};
        let fake = std::sync::Arc::new(Fake::default());
        let settle = async |cx: &mut gpui::AsyncApp, ms: u64| {
            cx.background_executor().timer(Duration::from_millis(ms)).await;
        };
        let draft = |cx: &mut gpui::AsyncApp| window.update(cx, |s, _, cx| s.agent_input.read(cx).text()).unwrap_or_default();
        let on = |cx: &mut gpui::AsyncApp| window.update(cx, |s, _, _| s.voice.as_ref().map(|v| (v.stage, v.partial.clone()))).ok().flatten();
        let (had_ledger, had_atlas) = window
            .update(cx, |s, _, cx| {
                s.voice_fake = Some(fake.clone());
                s.set_scope(None, None, cx);
                let had = (s.project_threads.contains_key("ledger"), s.project_threads.contains_key("atlas-api"));
                s.show_agent("ledger", cx);
                s.agent_input.update(cx, |i, cx| i.set_text("Fix the tests, please", cx));
                // The caret after "tests": the transcript goes there, not at the end.
                s.agent_input.update(cx, |i, cx| i.select(13..13, cx));
                s.agent_files = vec![("a.png".into(), "/tmp/a.png".into())];
                s.voice_start(1, cx);
                had
            })
            .unwrap_or((true, true));
        // Until the microphone is on, words are not heard and Stop only ends it.
        fake.hear(Heard::Partial("too early".into()));
        settle(cx, 60).await;
        let starting = on(cx) == Some((crate::voice::Stage::Starting, String::new()));
        fake.hear(Heard::Ready);
        fake.hear(Heard::Partial("and the".into()));
        settle(cx, 60).await;
        let listening = on(cx) == Some((crate::voice::Stage::Listening, "and the".to_string())) && draft(cx) == "Fix the tests and the, please";
        let _ = window.update(cx, |s, _, cx| s.voice_stop(cx));
        let asked = fake.asked();
        // The recognizer answers twice: only the first is used.
        fake.hear(Heard::Final("and the docs".into()));
        fake.hear(Heard::Final("and the docs".into()));
        settle(cx, 60).await;
        let once = draft(cx) == "Fix the tests and the docs, please"
            && on(cx).is_none()
            && window.update(cx, |s, _, _| s.agent_files.len() == 1).unwrap_or(false);
        println!("     dictation: listening {listening}, asked {asked:?}, draft {:?}", draft(cx));
        check("dictation types what it hears at the caret as it hears it, and the final words take their place once", starting && listening && asked == ["stop"] && once);
        // Cancel, then a late transcript: nothing changes.
        let before = draft(cx);
        let _ = window.update(cx, |s, _, cx| s.voice_start(1, cx));
        fake.hear(Heard::Ready);
        // A selection the words replaced comes back too.
        let _ = window.update(cx, |s, _, cx| s.agent_input.update(cx, |i, cx| i.select(0..3, cx)));
        fake.hear(Heard::Partial("never mind".into()));
        settle(cx, 60).await;
        let late = fake.tell.lock().unwrap().clone();
        let _ = window.update(cx, |s, _, cx| s.voice_cancel(cx));
        if let Some(late) = late {
            late(Heard::Final("never mind".into()));
        }
        settle(cx, 60).await;
        let cancelled = draft(cx) == before && on(cx).is_none() && fake.asked().contains(&"cancel");
        // A refusal, as when the microphone is not allowed, and a microphone that goes away.
        *fake.refuse.lock().unwrap() = Some("The microphone is turned off for co:op.".into());
        let _ = window.update(cx, |s, _, cx| s.voice_start(1, cx));
        let denied = on(cx).is_none() && draft(cx) == before;
        *fake.refuse.lock().unwrap() = None;
        let _ = window.update(cx, |s, _, cx| s.voice_start(1, cx));
        fake.hear(Heard::Ready);
        fake.hear(Heard::Partial("half a".into()));
        fake.hear(Heard::Failed("The microphone stopped. Nothing was inserted.".into()));
        settle(cx, 60).await;
        // An interruption keeps the words typed so far.
        let lost = on(cx).is_none() && draft(cx).contains("half a");
        let _ = window.update(cx, |s, _, cx| s.agent_input.update(cx, |i, cx| i.set_text(&before, cx)));
        check("a cancelled or refused dictation leaves the draft as it was, an interrupted one keeps its words, and a late transcript is ignored", cancelled && denied && lost);
        // Words the person changed are theirs: the dictation ends and types no more.
        let _ = window.update(cx, |s, _, cx| s.voice_start(1, cx));
        fake.hear(Heard::Ready);
        fake.hear(Heard::Partial("one two".into()));
        settle(cx, 60).await;
        let _ = window.update(cx, |s, _, cx| s.agent_input.update(cx, |i, cx| i.set_text("mine now", cx)));
        fake.hear(Heard::Partial("one two three".into()));
        settle(cx, 60).await;
        let kept = on(cx).is_none() && draft(cx) == "mine now";
        let _ = window.update(cx, |s, _, cx| s.agent_input.update(cx, |i, cx| i.set_text(&before, cx)));
        check("a dictation whose words the person changed ends and types no more", kept);
        // Listing a secret: the form refuses an empty entry and closes once the entry is taken.
        let _ = window.update(cx, |s, window, cx| s.open_secret_add("atlas-api", window, cx));
        let _ = window.update(cx, |s, _, cx| s.save_secret_add(cx));
        let refused = window.update(cx, |s, _, _| s.secret_add.as_ref().is_some_and(|a| a.tried && !a.busy) && crate::views::secrets::url_fault("example.com").is_some() && crate::views::secrets::name_fault("gh token").is_some() && crate::views::secrets::url_fault("https://api.github.com/**").is_none()).unwrap_or(false);
        let _ = window.update(cx, |s, _, cx| {
            s.secret_name.update(cx, |i, cx| i.set_text("GH_TOKEN", cx));
            if let Some((_, url)) = s.secret_add.as_ref().and_then(|a| a.rows.first()) {
                url.clone().update(cx, |i, cx| i.set_text("https://api.github.com/**", cx));
            }
            s.save_secret_add(cx);
        });
        let closed = window.update(cx, |s, _, _| s.secret_add.is_none()).unwrap_or(false);
        check("the form that lists a secret refuses an empty entry and closes once the entry is taken", refused && closed);
        // Taking a secret off the list asks once more first; the armed row is forgotten once it acts.
        let _ = window.update(cx, |s, _, cx| {
            s.secret_remove = Some(("GH_TOKEN".into(), "atlas-api".into()));
            s.delete_secret("GH_TOKEN", "atlas-api", cx);
        });
        let disarmed = window.update(cx, |s, _, _| s.secret_remove.is_none()).unwrap_or(false);
        check("removing a listed secret leaves no armed row behind", disarmed);
        // macOS refuses a permission: the message box offers its switch, with no alert, until the next try.
        let _ = window.update(cx, |s, _, cx| s.voice_start(1, cx));
        fake.hear(Heard::Off(crate::voice::Access::Speech));
        settle(cx, 60).await;
        let off = window.update(cx, |s, _, _| s.voice_off).ok().flatten();
        let offered = on(cx).is_none() && draft(cx) == before && off == Some((1, crate::voice::Access::Speech));
        let _ = window.update(cx, |s, _, cx| s.voice_start(1, cx));
        let cleared = window.update(cx, |s, _, _| s.voice_off.is_none()).unwrap_or(false);
        let _ = window.update(cx, |s, _, cx| s.voice_cancel(cx));
        check("a permission macOS refuses shows its Settings switch in the message box, until the next try", offered && cleared);
        // Another conversation opens while it listens: the session ends and its words go nowhere.
        let _ = window.update(cx, |s, _, cx| s.voice_start(1, cx));
        fake.hear(Heard::Ready);
        fake.hear(Heard::Partial("for ledger only".into()));
        settle(cx, 60).await;
        let late = fake.tell.lock().unwrap().clone();
        let _ = window.update(cx, |s, _, cx| s.show_agent("atlas-api", cx));
        settle(cx, 600).await;
        if let Some(late) = late {
            late(Heard::Final("for ledger only".into()));
        }
        settle(cx, 60).await;
        let other = draft(cx);
        let _ = window.update(cx, |s, _, cx| s.show_agent("ledger", cx));
        let moved = on(cx).is_none() && !other.contains("for ledger only");
        check("dictation ends when its conversation is left, and its words do not reach the other conversation", moved);
        let _ = window.update(cx, |s, _, cx| {
            s.voice_cancel(cx);
            s.voice_fake = None;
            s.agent_files.clear();
            s.agent_input.update(cx, |i, cx| i.set_text("", cx));
            s.switch_agent(None, cx);
            if !had_ledger {
                s.project_threads.remove("ledger");
            }
            if !had_atlas {
                s.project_threads.remove("atlas-api");
            }
            s.go(Page::Overview, cx);
        });
        send(cx, vec![]);
    }
    // A search hit in a long conversation opens at its message, not at the end; a message
    // that is gone leaves the conversation alone.
    {
        let said = |n: usize| format!("Message {n} of a long conversation.\n\nIt has a second paragraph, so each row is a few lines tall.");
        let items: Vec<acp::Item> = (0..120).map(|n| if n % 2 == 0 { acp::Item::You(said(n)) } else { acp::Item::Agent(said(n)) }).collect();
        let long = acp::Thread::shown(items, acp::State::Off);
        let had = window
            .update(cx, |s, _, cx| {
                s.set_scope(Some("ledger".into()), None, cx);
                let had = s.project_threads.insert("ledger".into(), long.clone());
                s.show_agent("ledger", cx);
                had
            })
            .ok()
            .flatten();
        for _ in 0..3 {
            let _ = cx.update_window(any, |_, window, cx| window.draw(cx).clear(cx));
        }
        let at_end = window.update(cx, |s, _, _| f32::from(s.scroll("agent-thread").handle.offset().y)).unwrap_or(0.0);
        // The file had three items the app does not keep before it: the place is off by three.
        let _ = window.update(cx, |s, _, cx| s.show_said(Some(long.clone()), Some((43, crate::search::text_mark(&said(40)))), cx));
        for _ in 0..4 {
            let _ = cx.update_window(any, |_, window, cx| window.draw(cx).clear(cx));
        }
        let (offset, max, marked, waiting, drawn) = window
            .update(cx, |s, _, _| {
                let handle = s.scroll("agent-thread").handle;
                (f32::from(handle.offset().y), f32::from(handle.max_offset().y), s.talk_marked.get().map(|m| m.1), s.talk_goto.get().is_some(), s.talk_drawn.get())
            })
            .unwrap_or_default();
        let shown = marked == Some(40) && !waiting && offset < -1.0 && offset > at_end + 1.0 && drawn.1 <= 40 && drawn.1 + drawn.0 > 40 && drawn.0 < 120;
        let _ = window.update(cx, |s, _, cx| s.show_said(Some(long.clone()), Some((40, crate::search::text_mark("words nobody said"))), cx));
        let _ = cx.update_window(any, |_, window, cx| window.draw(cx).clear(cx));
        let left = window.update(cx, |s, _, _| s.talk_goto.get().is_none() && (f32::from(s.scroll("agent-thread").handle.offset().y) - offset).abs() < 0.5).unwrap_or(false);
        println!("     hit message: offset {offset:.0} of {max:.0} (end {at_end:.0}), marked {marked:?}, drawn {drawn:?}; gone message left alone {left}");
        check("a search hit in a conversation opens at its message and marks it; a message that is gone moves nothing", shown && left);
        let _ = window.update(cx, |s, _, cx| {
            match had {
                Some(thread) => s.project_threads.insert("ledger".into(), thread),
                None => s.project_threads.remove("ledger"),
            };
            s.talk_marked.set(None);
            s.switch_agent(None, cx);
            s.set_scope(None, None, cx);
            s.go(Page::Overview, cx);
        });
        send(cx, vec![]);
    }
    // A leading "?" searches text: Return in the field opens the first match, and Down then
    // Return opens the row the keyboard is on.
    let searched = |cx: &mut gpui::AsyncApp| window.update(cx, |s, _, _| s.text_search.found.as_ref().map_or(0, |f| f.hits.len())).unwrap_or(0);
    let _ = window.update(cx, |s, _, cx| s.go(Page::Overview, cx));
    key(cx, "cmd-p");
    write(cx, "?webhook");
    for _ in 0..60 {
        if searched(cx) > 0 {
            break;
        }
        cx.background_executor().timer(Duration::from_millis(50)).await;
    }
    send(cx, vec![]);
    let hits = searched(cx);
    key(cx, "enter");
    send(cx, vec![]);
    let first_opened = window.update(cx, |s, _, _| s.run_menu.is_none() && s.page == Page::Tasks && s.text_search.found.is_none()).unwrap_or(false);
    let _ = window.update(cx, |s, _, cx| s.go(Page::Overview, cx));
    key(cx, "cmd-p");
    write(cx, "?webhook");
    for _ in 0..60 {
        if searched(cx) > 0 {
            break;
        }
        cx.background_executor().timer(Duration::from_millis(50)).await;
    }
    send(cx, vec![]);
    for _ in 0..3 {
        key(cx, "down");
    }
    send(cx, vec![]);
    let on_third = window.update(cx, |s, _, _| s.switch_rows.borrow().1).unwrap_or(None);
    key(cx, "enter");
    send(cx, vec![]);
    let row_opened = window
        .update(cx, |s, _, _| s.run_menu.is_none() && s.page == Page::Review && matches!(s.landing, Some(ui::Landing::Fork { .. })))
        .unwrap_or(false);
    check(
        "\"?\" in the switcher searches text; Return opens the first match and Down then Return the focused one",
        hits == 5 && first_opened && on_third == Some(2) && row_opened,
    );
    println!("     text search: {hits} hits; first opened {first_opened}; focused row {on_third:?}; row opened {row_opened}");
    // A press on the switcher's scrollbar, beside its thumb or on it and dragged, scrolls the
    // rows and opens none: the rows keep clear of the bar's strip.
    key(cx, "cmd-p");
    send(cx, vec![]);
    let rows = window.update(cx, |s, _, _| s.scroll("switch-rows").handle).ok();
    // From the first row, so the thumb is at the top of its strip.
    if let Some(h) = &rows {
        h.set_offset(point(px(0.), px(0.)));
    }
    send(cx, vec![]);
    let (bounds, long) = rows.as_ref().map_or((gpui::Bounds::default(), false), |h| (h.bounds(), h.max_offset().y > px(0.)));
    let before = window.update(cx, |s, _, _| (s.page, s.task.clone(), s.landing.clone())).ok();
    let lane = bounds.right() - px(4.);
    let modifiers = Modifiers::default();
    let press = |cx: &mut gpui::AsyncApp, from: gpui::Point<gpui::Pixels>, to: gpui::Point<gpui::Pixels>| {
        send(
            cx,
            vec![
                PlatformInput::MouseMove(MouseMoveEvent { position: from, pressed_button: None, modifiers }),
                PlatformInput::MouseDown(MouseDownEvent { button: MouseButton::Left, position: from, modifiers, click_count: 1, first_mouse: false }),
                PlatformInput::MouseMove(MouseMoveEvent { position: to, pressed_button: Some(MouseButton::Left), modifiers }),
                PlatformInput::MouseUp(MouseUpEvent { button: MouseButton::Left, position: to, modifiers, click_count: 1 }),
            ],
        );
    };
    let beside = point(lane, bounds.bottom() - px(12.));
    press(cx, beside, beside);
    press(cx, point(lane, bounds.top() + px(12.)), point(lane, bounds.top() + px(60.)));
    let kept = window
        .update(cx, |s, _, _| {
            let same = before.as_ref() == Some(&(s.page, s.task.clone(), s.landing.clone()));
            (s.run_menu == Some(views::switcher::MENU), same, f32::from(s.scroll("switch-rows").handle.offset().y))
        })
        .ok();
    key(cx, "escape");
    send(cx, vec![]);
    check(
        "a press or drag on the switcher's scrollbar scrolls its rows and opens none",
        long && kept.is_some_and(|(open, same, at)| open && same && at < 0.0),
    );
    if !kept.is_some_and(|(open, same, _)| open && same) {
        println!("     switcher open and on the same page after the presses: {kept:?}");
    }
    // The GitHub Actions jobs list keeps the bar's strip clear while its jobs overflow, so a press
    // beside the thumb opens no job. A job's press opens GitHub, so the strip is pressed only once
    // the rows are seen to keep clear of it.
    let page = window.update(cx, |s, _, cx| (s.page, s.stage_demo_jobs(12, cx)).0).ok();
    send(cx, vec![]);
    send(cx, vec![]);
    let list = drawn_box(any, cx, "github jobs list").await;
    let job = drawn_box(any, cx, "github job").await;
    let clear = list.zip(job).filter(|(list, job)| job.right() <= list.right() - px(crate::pieces::MENU_BAR_STRIP) + px(0.5));
    if let Some((list, _)) = clear {
        let beside = point(list.right() - px(4.), list.bottom() - px(12.));
        press(cx, beside, beside);
    }
    let still = window.update(cx, |s, _, _| s.run_menu == Some(views::review::actions::MENU) && s.page == Page::Review).unwrap_or(false);
    check("a press beside the thumb of the GitHub Actions jobs list opens no job", clear.is_some() && still);
    if clear.is_none() {
        println!("     the jobs list and a job: {list:?} {job:?}");
    }
    // Resting the pointer on a commit's checks mark opens the card a press opens, with the jobs it
    // already holds; a pass of the pointer opens nothing, the pointer can move into the card, and
    // leaving both closes it.
    let _ = window.update(cx, |s, _, cx| {
        s.stage_demo_jobs(12, cx);
        s.shut_run_menu(cx);
    });
    let move_to = |cx: &mut gpui::AsyncApp, position: gpui::Point<gpui::Pixels>| {
        send(cx, vec![PlatformInput::MouseMove(MouseMoveEvent { position, pressed_button: None, modifiers: Modifiers::default() })]);
    };
    let jobs_open = |cx: &mut gpui::AsyncApp| window.update(cx, |s, _, _| s.run_menu == Some(views::review::actions::MENU)).unwrap_or(false);
    let away = point(px(900.), px(20.));
    let (mut passed, mut rested, mut stays, mut closed) = (true, false, false, false);
    if let Some(mark) = drawn_at(any, cx, "github checks mark").await {
        move_to(cx, mark);
        move_to(cx, away);
        cx.background_executor().timer(Duration::from_millis(800)).await;
        send(cx, vec![]);
        passed = jobs_open(cx);
        // The page can draw the mark elsewhere meanwhile, so it is looked for again.
        let mark = drawn_at(any, cx, "github checks mark").await.unwrap_or(mark);
        move_to(cx, mark);
        rested = draw_until(any, cx, "the jobs card after a rest on the mark", |cx| jobs_open(cx)).await;
        if let Some(job) = drawn_at(any, cx, "github job").await.filter(|_| rested) {
            move_to(cx, job);
            cx.background_executor().timer(Duration::from_millis(600)).await;
            send(cx, vec![]);
            stays = jobs_open(cx);
        }
        move_to(cx, away);
        closed = draw_until(any, cx, "the jobs card closes after the pointer left", |cx| !jobs_open(cx)).await;
    }
    check("a rest on a commit's checks mark shows its jobs, the card stays under the pointer and closes after it leaves", !passed && rested && stays && closed);
    if passed || !(rested && stays && closed) {
        println!("     opened by a pass {passed}, by a rest {rested}, kept {stays}, closed {closed}");
    }
    let _ = window.update(cx, |s, _, cx| {
        s.shut_run_menu(cx);
        if let Some(page) = page {
            s.go(page, cx);
        }
    });
    send(cx, vec![]);
    // The switcher's empty field says where it goes; a menu that shares the field still says "Filter".
    let placeholder = |cx: &mut gpui::AsyncApp| window.update(cx, |s, _, cx| s.menu_filter.read(cx).placeholder().to_string()).unwrap_or_default();
    key(cx, "cmd-p");
    let switcher = placeholder(cx);
    key(cx, "escape");
    let _ = window.update(cx, |s, window, cx| s.toggle_filter_menu("labels", window, cx));
    let filter = placeholder(cx);
    let _ = window.update(cx, |s, _, cx| s.shut_run_menu(cx));
    send(cx, vec![]);
    check(
        "the switcher's field reads \"Go to a project, fork or task\" and a menu's reads \"Filter\"",
        switcher == views::switcher::PLACEHOLDER && filter == "Filter",
    );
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
    key(cx, "cmd-p");
    write(cx, "bulk task 2999");
    let drawn = window
        .update(cx, |s, _, cx| {
            let typed = s.menu_filter.read(cx).text();
            let find = |typed: &str| s.switcher.borrow().as_ref().map(|i| (i.entries.len(), views::switcher::find(&i.entries, typed, &s.scope)));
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
    check("Tab reaches the branch's Push button", tab_onto(cx, "tab", 0));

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

    // A running Auto review: its button opens the card that stops it, on a second press of Stop.
    // The simulated conversation never works, so it is set aside while the review stands running.
    let set_aside = window
        .update(cx, |s, _, cx| {
            let landing = s.landing.clone()?;
            let thread = s.project_threads.remove(landing.project()).map(|t| (landing.project().to_string(), t));
            s.first_reads.insert(landing, 0);
            s.auto_review_open = true;
            cx.notify();
            thread
        })
        .ok()
        .flatten();
    let press_stop = async |cx: &mut gpui::AsyncApp| {
        press_drawn(cx, "auto review stop").await;
        window.update(cx, |s, _, _| s.landing.as_ref().is_some_and(|l| s.first_reads.contains_key(l))).unwrap_or(false)
    };
    let after_one = press_stop(cx).await;
    // The press came before the tooltip opened: it must say what the next press does, not the first.
    check("the armed Stop review's tooltip asks for the second press", drawn_box(any, cx, "tip Press again to stop the review").await.is_some());
    let after_two = press_stop(cx).await;
    check("Stop in a running Auto review's card asks for a second press, then stops the review", after_one && !after_two);
    let _ = window.update(cx, |s, _, cx| {
        s.auto_review_open = false;
        if let Some((project, thread)) = set_aside {
            s.project_threads.insert(project, thread);
        }
        cx.notify();
    });

    // A saved subtask is rewritten in its row, and a focused field lights its frame.
    let _ = window.update(cx, |s, window, cx| {
        s.go(Page::Tasks, cx);
        s.start_task(window, cx);
        s.create_details = true;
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
            s.create_details = false;
            dropped
        })
        .unwrap_or(false);
    let saved = saved && dropped;
    check("a saved subtask is rewritten in its row, Return keeps it, and one left empty is removed", lit && saved);

    // Blocked activity: coop's setup checks come in on the chip, and a row opens the site's panel.
    let _ = window.update(cx, |s, _, cx| {
        s.go(Page::Network, cx);
        s.open_activity(true, false, cx);
    });
    send(cx, vec![]);
    snap(cx, "blocked-activity");
    // A bar chart is one Tab stop: Left goes to its newest bar and shows the bar's card, Right
    // stays on it. The activity bars first, then the Loadout page's use chart.
    let bars = |cx: &mut gpui::AsyncApp, name: &'static str| {
        let _ = window.update(cx, |s, window, cx| {
            let stop = s.scroll_stop(name, cx);
            window.focus(&stop, cx);
            cx.notify();
        });
        send(cx, vec![]);
        let _ = crate::controls::take_place("keyed bar");
        key(cx, "left");
        send(cx, vec![]);
        let at = window.update(cx, |s, _, _| s.bar_keys.borrow().get(name).and_then(|k| k.get())).ok().flatten();
        key(cx, "right");
        send(cx, vec![]);
        let stays = window.update(cx, |s, _, _| s.bar_keys.borrow().get(name).and_then(|k| k.get())).ok().flatten();
        let card = crate::controls::take_place("keyed bar").is_some();
        let ok = at.is_some() && stays == at && card;
        if !ok {
            println!("      {name}: at {at:?} stays {stays:?} card {card}");
        }
        ok
    };
    // The columns move one place back as the hour turns, so a try that crossed it is made again.
    let hour = || std::time::SystemTime::now().duration_since(std::time::UNIX_EPOCH).map_or(0, |d| d.as_secs() / 3600);
    let bars = |cx: &mut gpui::AsyncApp, name: &'static str| {
        let began = hour();
        bars(cx, name) || (hour() != began && bars(cx, name))
    };
    let activity_bars = bars(cx, "activity-bars");
    snap(cx, "activity-bars-key");
    let _ = window.update(cx, |s, _, cx| {
        s.activity.open = false;
        // The demo's servers and secrets have uses in the last day, so the tiles have lines.
        s.shared().update(|w| {
            crate::demo::secrets(w, "atlas-api");
            crate::demo::loadout(w, "atlas-api");
        });
        s.go(Page::Loadout, cx);
    });
    send(cx, vec![]);
    check("the activity bars are one Tab stop, where Left and Right show a bar's card", activity_bars);
    let asked = window.update(cx, |s, _, cx| {
        let dir = s.shared().world.lock().ok()?.project("atlas-api")?.path.clone();
        let thread = acp::Thread::shown_in(&dir, vec![acp::Item::You("Read the ticket.".into())], acp::State::Waiting);
        let old = s.project_threads.insert("atlas-api".into(), thread.clone());
        Some((s.try_asked_mcp((thread.key(), 1, 0), &dir, cx), thread, old))
    });
    if let Some((checks, thread, old)) = asked.ok().flatten() {
        checks.into_iter().for_each(|(name, ok)| check(name, ok));
        // A sentence that needs a new box ends the idle one first and is said once.
        let _ = window.update(cx, |s, _, cx| {
            s.tell_mcp_added(thread.key(), "linear");
            cx.notify();
        });
        send(cx, vec![]);
        // No agent starts here, so each sentence ends as a note that it was not sent.
        let said = |what: &str| thread.items().iter().filter(|i| matches!(i, acp::Item::Note(t) if t.starts_with("Not sent, because") && t.contains(what))).count();
        for _ in 0..40 {
            if said("linear is added") > 0 {
                break;
            }
            cx.background_executor().timer(std::time::Duration::from_millis(50)).await;
            let _ = window.update(cx, |_, _, cx| cx.notify());
            send(cx, vec![]);
        }
        check("a declined and an added server are each told once, and a box that did not start says so", said("declined linear") == 1 && said("linear is added") == 1);
        let _ = window.update(cx, |s, _, _| {
            s.project_threads.remove("atlas-api");
            old.map(|old| s.project_threads.insert("atlas-api".into(), old));
        });
    } else {
        check("an asked server has a project to go to", false);
    }
    let mut opened = Vec::new();
    for step in ["all", "mcp", "ssh", "secrets", "one", "mcp-form", "mcp-new", "ssh-form", "ssh-new"] {
        let _ = window.update(cx, |s, _, cx| {
            s.clear_network_panel();
            s.loadout_step(step, cx);
        });
        send(cx, vec![]);
        opened.push(window.update(cx, |s, _, _| (s.loadout.tab, s.loadout.mcp.is_some(), s.loadout.ssh.is_some())).ok());
    }
    let wanted = [(None, false, false), (Some(Kind::Mcp), false, false), (Some(Kind::Ssh), false, false), (Some(Kind::Secrets), false, false), (Some(Kind::Mcp), false, false), (Some(Kind::Mcp), true, false), (Some(Kind::Mcp), true, false), (Some(Kind::Ssh), false, true), (Some(Kind::Ssh), false, true)];
    // One press leaves the form, the next the table.
    let mut left = Vec::new();
    for _ in 0..2 {
        let _ = window.update(cx, |s, _, cx| s.dismiss(cx));
        left.push(window.update(cx, |s, _, _| (s.loadout.panel(), s.loadout.tab)).ok());
    }
    check(
        "the Loadout page opens each table and form, and Escape leaves the form and then the table",
        opened == wanted.map(Some) && left == [Some((false, Some(Kind::Ssh))), Some((false, None))],
    );
    // A skill opens with its text, a project's own one to read and share, and the import with what
    // it found; the switch of a row gives the skill to the project.
    let mut skills = Vec::new();
    for step in ["skills", "skill-form", "skill-own", "skill-new", "skill-import"] {
        let _ = window.update(cx, |s, _, cx| {
            s.clear_network_panel();
            s.loadout_step(step, cx);
        });
        send(cx, vec![]);
        skills.push(window.update(cx, |s, _, _| (s.loadout.tab == Some(Kind::Skills), s.loadout.skill.is_some(), s.loadout.import.is_some())).ok());
        let _ = window.update(cx, |s, _, cx| if s.loadout.panel() { s.dismiss(cx) });
        skills.push(window.update(cx, |s, _, _| (s.loadout.tab == Some(Kind::Skills), s.loadout.panel(), false)).ok());
    }
    let (none, form, import) = ((true, false, false), (true, true, false), (true, false, true));
    check("the Skills table opens a skill, a project's own one, a new one and the import, and Escape leaves each", skills == [none, none, form, none, form, none, form, none, import, none].map(Some));
    // A secret's form can be open in the chat drawer beside a server's panel: a key goes to the
    // field that has the keyboard, and never into the other form.
    let typed = window.update(cx, |s, window, cx| {
        use crate::views::secrets::ValueIn;
        s.loadout_step("mcp-new", cx);
        let server = s.loadout.mcp.take();
        s.open_secret_add("atlas-api", window, cx);
        s.loadout.mcp = server;
        let press = gpui::KeyDownEvent { keystroke: gpui::Keystroke { key_char: Some("x".into()), ..gpui::Keystroke::parse("x").unwrap() }, is_held: false, prefer_character_input: false };
        s.secret_key(ValueIn::Add, &press, cx);
        let first = s.values_empty();
        s.secret_key(ValueIn::Mcp, &press, cx);
        let both = s.values_empty();
        s.secret_add = None;
        s.clear_network_panel();
        (first, both)
    });
    check("a key typed in one open value field never lands in another form", typed.ok() == Some(((Some(true), Some(false)), (Some(false), Some(false)))));
    // The form that lists a secret opens with the keyboard in the name. One Tab goes to the value
    // below it, and not past it to the request.
    let _ = window.update(cx, |s, window, cx| s.open_secret_add("atlas-api", window, cx));
    draw_until(window.into(), cx, "the form that lists a secret is drawn", |_| true).await;
    let tabbed = window.update(cx, |s, window, cx| {
        let named = gpui::Focusable::focus_handle(s.secret_name.read(cx), cx).is_focused(window);
        window.focus_next(cx);
        let valued = s.secret_add.as_ref().and_then(|a| a.focus.as_ref()).is_some_and(|value| value.is_focused(window));
        s.secret_add = None;
        s.clear_network_panel();
        (named, valued)
    });
    check("Tab from a new secret's name goes to its value", tabbed.ok() == Some((true, true)));
    let _ = window.update(cx, |s, window, cx| {
        window.blur(cx);
        s.shared().update(|w| w.projects.iter_mut().for_each(|p| p.secrets = None));
        s.set_scope(None, None, cx);
        s.go(Page::Network, cx);
        s.open_activity(true, false, cx);
    });
    send(cx, vec![]);
    let setup = |cx: &mut gpui::AsyncApp| window.update(cx, |s, _, _| s.activity.setup).unwrap_or(false);
    let hidden = !setup(cx);
    press_drawn(cx, "activity-setup").await;
    let shown = setup(cx);
    press_drawn(cx, "activity-setup").await;
    check("coop's setup checks are hidden until their chip is pressed", hidden && shown && !setup(cx));
    press_drawn(cx, "activity row 0").await;
    send(cx, vec![]);
    // A row opens the site's panel beside the list, which stays open.
    let opened = window.update(cx, |s, _, _| s.blocked.is_some() && s.showing_activity()).unwrap_or(false);
    check("a blocked try's row opens that site's panel beside the list", opened);
    // The panel's Allow is pressed where it was last drawn, found by name.
    let press = |cx: &mut gpui::AsyncApp, name: &str| {
        let at = window.update(cx, |s, _, _| s.scroll(name).handle.bounds()).ok().filter(|b| b.size.width > px(0.));
        if let Some(b) = at {
            click(cx, f32::from(b.center().x), f32::from(b.center().y));
        }
        send(cx, vec![]);
        at.is_some()
    };
    let pressed = press(cx, "blocked-save");
    check("Allow on the fix opens access review", pressed && window.update(cx, |s, _, _| s.approval.is_some() && s.blocked.is_none()).unwrap_or(false));

    // The flows of the keyboard design, each from a freshly seeded world, each with keys alone
    // and within the count the design gives it. `rest` stands for the moment a person takes
    // between keys: the guards on Approve, Merge and a menu's first entry refuse a key that
    // follows at once.
    let keys_used = std::cell::Cell::new(0usize);
    let fresh_in = |cx: &mut gpui::AsyncApp, project: Option<&'static str>| {
        let _ = window.update(cx, |s, window, cx| {
            crate::demo::reseed(&s.shared());
            s.close_task(cx);
            s.sheet = None;
            s.approval = None;
            s.blocked = None;
            s.activity.open = false;
            s.set_scope(project.map(str::to_string), None, cx);
            s.go(Page::Overview, cx);
            window.blur(cx);
        });
        send(cx, vec![]);
        keys_used.set(0);
        mouse_sent.get()
    };
    let fresh = |cx: &mut gpui::AsyncApp| fresh_in(cx, None);
    let stroke = |cx: &mut gpui::AsyncApp, stroke: &'static str| {
        let _ = window.update(cx, |s, _, _| s.rest());
        key(cx, stroke);
        send(cx, vec![]);
        keys_used.set(keys_used.get() + 1);
    };
    let letter = |cx: &mut gpui::AsyncApp, c: &'static str| {
        let _ = cx.update_window(any, |_, window, cx| {
            window.dispatch_keystroke(Keystroke { modifiers: Modifiers::default(), key: c.to_lowercase().into(), key_char: Some(c.into()) }, cx);
        });
        send(cx, vec![]);
        keys_used.set(keys_used.get() + 1);
    };
    let decisions = |cx: &mut gpui::AsyncApp| {
        window.update(cx, |s, _, _| s.shared().world.lock().map(|w| w.needs.iter().filter(|n| n.action == "Answer").count()).unwrap_or(0)).unwrap_or(0)
    };
    // Down, then Up, until the Needs page's cursor is on the need with these words in its title.
    // Finding the row is the "n" of a flow's count, which the pointer has to find as well.
    let need_on = |cx: &mut gpui::AsyncApp, title: &'static str, project: &'static str| {
        window
            .update(cx, |s, _, _| {
                let w = s.shared().world.lock().unwrap_or_else(|e| e.into_inner());
                w.needs.iter().any(|n| n.title.contains(title) && n.project == project && s.need_cursor.as_ref() == Some(&crate::ui::need_key(n)))
            })
            .unwrap_or(false)
    };
    let down_to = |cx: &mut gpui::AsyncApp, title: &'static str, project: &'static str| {
        // The cursor starts on the need it was on last, which may be under the wanted one.
        for (arrow, most) in [("down", 12), ("up", 24)] {
            let mut pressed = 0;
            while !need_on(cx, title, project) && pressed < most {
                key(cx, arrow);
                send(cx, vec![]);
                pressed += 1;
            }
        }
        need_on(cx, title, project)
    };
    // 1. Answer a blocked decision with the recommended option: 5 keys.
    let mouse = fresh(cx);
    let before = decisions(cx);
    stroke(cx, "ctrl-2");
    let found = down_to(cx, "Keep the", "atlas-api");
    stroke(cx, "enter");
    stroke(cx, "shift-tab");
    stroke(cx, "enter");
    let recommended =
        window.update(cx, |s, _, cx| !s.answer_text(cx).is_empty() && s.answer_text(cx) == s.open_choices().options.first().cloned().unwrap_or_default()).unwrap_or(false);
    stroke(cx, "cmd-enter");
    check(
        "flow: a blocked decision is answered with its recommendation in 5 keys and no pointer",
        found && recommended && decisions(cx) + 1 == before && keys_used.get() <= 5 && mouse_sent.get() == mouse,
    );
    // 2. The same with another option, by its letter: 4 keys.
    let mouse = fresh(cx);
    let before = decisions(cx);
    stroke(cx, "ctrl-2");
    let found = down_to(cx, "Keep the", "atlas-api");
    stroke(cx, "enter");
    letter(cx, "B");
    let typed = window.update(cx, |s, _, cx| s.answer_input.read(cx).text() == "B").unwrap_or(false);
    stroke(cx, "cmd-enter");
    check(
        "flow: a blocked decision is answered with another option's letter in 4 keys and no pointer",
        found && typed && decisions(cx) + 1 == before && keys_used.get() <= 4 && mouse_sent.get() == mouse,
    );
    // 3. Start the loop, with a project in scope: the column's button is above its top card.
    let mouse = fresh_in(cx, Some("dispatch"));
    stroke(cx, "ctrl-3");
    stroke(cx, "cmd-up");
    stroke(cx, "up");
    let _ = window.update(cx, |s, _, _| s.toast = None);
    stroke(cx, "enter");
    let started = window.update(cx, |s, _, _| s.toast.as_ref().is_some_and(|t| t.text.contains("started on dispatch"))).unwrap_or(false);
    check("flow: the loop is started in 4 keys and no pointer", started && keys_used.get() <= 4 && mouse_sent.get() == mouse);
    // 4. Review and merge a fork: the fork is tested first, then Merge asks, then it merges.
    let forks = |cx: &mut gpui::AsyncApp| {
        window.update(cx, |s, _, _| s.shared().world.lock().map(|w| w.project("atlas-api").map_or(0, |p| p.forks.len())).unwrap_or(0)).unwrap_or(0)
    };
    let mouse = fresh(cx);
    let before = forks(cx);
    stroke(cx, "ctrl-4");
    stroke(cx, "enter");
    stroke(cx, "shift-tab");
    stroke(cx, "shift-tab");
    let on_main = window.update(cx, |s, window, _| s.confirm_opener[0].is_focused(window)).unwrap_or(false);
    stroke(cx, "enter");
    let tested = wait_op(cx).await == Some(0);
    send(cx, vec![]);
    stroke(cx, "enter");
    let asked = window.update(cx, |s, window, _| s.confirm_merge && s.confirm_focus.is_focused(window)).unwrap_or(false);
    stroke(cx, "enter");
    let merged = wait_op(cx).await == Some(0);
    send(cx, vec![]);
    check(
        "flow: a fork is tested, then merged after its question, in 7 keys and no pointer",
        on_main && tested && asked && merged && forks(cx) + 1 == before && keys_used.get() <= 7 && mouse_sent.get() == mouse,
    );
    // 5. Approve a network request: 3 keys and the arrows to its row.
    let approvals = |cx: &mut gpui::AsyncApp| {
        window.update(cx, |s, _, _| s.shared().world.lock().map(|w| w.projects.iter().filter(|p| p.policy.as_ref().is_some_and(|p| p.pending.is_some())).count()).unwrap_or(0)).unwrap_or(0)
    };
    let mouse = fresh(cx);
    let before = approvals(cx);
    stroke(cx, "ctrl-2");
    let found = down_to(cx, "New runs need your approval", "ledger");
    stroke(cx, "enter");
    let opened = window.update(cx, |s, _, _| s.approval.as_deref() == Some("ledger")).unwrap_or(false);
    stroke(cx, "cmd-enter");
    cx.background_executor().timer(Duration::from_millis(300)).await;
    send(cx, vec![]);
    check(
        "flow: a network request is approved in 3 keys and no pointer",
        found && opened && approvals(cx) + 1 == before && keys_used.get() <= 3 && mouse_sent.get() == mouse,
    );
    // 6. Open a task and send its agent a message: 3 keys, the arrow to the card and the text.
    // A letter typed in the task's panel starts the message.
    let mouse = fresh(cx);
    stroke(cx, "ctrl-3");
    stroke(cx, "down");
    stroke(cx, "enter");
    let open = window.update(cx, |s, _, _| s.task.is_some()).unwrap_or(false);
    letter(cx, "h");
    letter(cx, "i");
    let written = window.update(cx, |s, _, cx| s.thread_input.read(cx).text() == "hi").unwrap_or(false);
    stroke(cx, "enter");
    let sent = window.update(cx, |s, _, cx| s.thread_input.read(cx).text().is_empty() && s.task.clone().is_some_and(|t| s.threads.contains_key(&t))).unwrap_or(false);
    check(
        "flow: a task is opened and its agent gets a typed message in 4 keys beside the text and no pointer",
        open && written && sent && keys_used.get() <= 4 + 2 && mouse_sent.get() == mouse,
    );
    // 7. Switch project: 2 keys and the arrow to it.
    let mouse = fresh(cx);
    // The flow starts with the keyboard in a page, which a page key puts there.
    key(cx, "ctrl-3");
    send(cx, vec![]);
    stroke(cx, "ctrl-shift-tab");
    stroke(cx, "down");
    stroke(cx, "enter");
    let scoped = window.update(cx, |s, _, _| s.scope.project.is_some()).unwrap_or(false);
    check("flow: a project is put in scope in 3 keys and no pointer", scoped && keys_used.get() <= 3 && mouse_sent.get() == mouse);
    // Create a task: the form's key, its title, Return.
    let tasks = |cx: &mut gpui::AsyncApp| {
        window.update(cx, |s, _, _| s.shared().world.lock().map(|w| w.projects.iter().map(|p| p.tasks.len()).sum::<usize>()).unwrap_or(0)).unwrap_or(0)
    };
    let mouse = fresh_in(cx, Some("dispatch"));
    let before = tasks(cx);
    stroke(cx, "cmd-n");
    letter(cx, "x");
    stroke(cx, "enter");
    cx.background_executor().timer(Duration::from_millis(300)).await;
    send(cx, vec![]);
    let filed = window.update(cx, |s, _, _| !s.creating).unwrap_or(false) && tasks(cx) == before + 1;
    check("flow: a task is created in 2 keys beside its title and no pointer", filed && keys_used.get() <= 2 + 1 && mouse_sent.get() == mouse);
    // Change a setting: Settings, Tab to the switch, Space.
    let mouse = fresh(cx);
    let prefs = |cx: &mut gpui::AsyncApp| window.update(cx, |s, _, _| s.preferences).ok();
    let was = prefs(cx);
    stroke(cx, "cmd-,");
    for _ in 0..7 {
        stroke(cx, "tab");
    }
    stroke(cx, "space");
    let changed = matches!((was, prefs(cx)), (Some(a), Some(b)) if a.build_idle != b.build_idle);
    let still_open = window.update(cx, |s, _, _| s.sheet.is_some()).unwrap_or(false);
    stroke(cx, "space");
    stroke(cx, "escape");
    check(
        "flow: a setting is changed in 9 keys and no pointer, and Settings stays open until Escape",
        changed && still_open && prefs(cx) == was && window.update(cx, |s, _, _| s.sheet.is_none()).unwrap_or(false) && mouse_sent.get() == mouse,
    );
    // The flows used up needs and forks: the checks after this one start from the seed again.
    // The held guide, on a clock the test owns: Control alone for 300 ms shows it.
    let _ = fresh(cx);
    let read = |cx: &mut gpui::AsyncApp, control: bool, others: bool, active: bool, at: f64| {
        window
            .update(cx, |s, _, cx| {
                s.guide_read(control, others, active, at, cx);
                s.guide_shown()
            })
            .unwrap_or(false)
    };
    let early = read(cx, true, false, true, 100.0) || read(cx, true, false, true, 100.299);
    let shown = read(cx, true, false, true, 100.31);
    send(cx, vec![]);
    snap(cx, "held-guide");
    check("Control held alone for 300 ms shows the guide, and not before", !early && shown);
    let line = window
        .update(cx, |s, _, _| {
            s.preferences.show_keys = true;
            let hidden = s.keys_strip().is_none();
            s.preferences.show_keys = false;
            hidden
        })
        .unwrap_or(false);
    check("the keys line is not drawn while the guide is up", line);
    // A key while it is up closes it and still does what it does: Control-3 opens Tasks.
    key(cx, "ctrl-3");
    send(cx, vec![]);
    let acted = window.update(cx, |s, _, _| !s.guide_shown() && s.page == Page::Tasks).unwrap_or(false);
    check("a key while the guide is up closes it and still acts", acted);
    check("the guide stays away until Control is released", !read(cx, true, false, true, 101.0));
    // A tap shows nothing, and neither does a key 100 ms into a hold, even after 300 ms.
    read(cx, false, false, true, 101.1);
    read(cx, true, false, true, 102.0);
    let tap = read(cx, false, false, true, 102.1);
    read(cx, true, false, true, 103.0);
    key(cx, "ctrl-1");
    send(cx, vec![]);
    let after_key = read(cx, true, false, true, 103.5);
    let ran = window.update(cx, |s, _, _| s.page == Page::Overview).unwrap_or(false);
    check("a tap shows nothing, and a key during the hold cancels it and runs", !tap && !after_key && ran);
    // Release closes it; Control with Shift shows nothing.
    read(cx, false, false, true, 104.0);
    read(cx, true, false, true, 105.0);
    let up = read(cx, true, false, true, 105.31);
    let released = read(cx, false, false, true, 105.4);
    read(cx, true, true, true, 106.0);
    let with_shift = read(cx, true, true, true, 106.5) || read(cx, true, false, true, 106.6);
    check("release closes the guide, and Control with Shift shows nothing", up && !released && !with_shift);
    // With a text field focused it shows, and the field's text is unchanged.
    read(cx, false, false, true, 107.0);
    let _ = window.update(cx, |s, window, cx| {
        s.page = Page::Tasks;
        s.find(window, cx);
        s.task_search.update(cx, |i, cx| i.set_text("log", cx));
    });
    send(cx, vec![]);
    let typed = window.update(cx, |s, _, cx| s.task_search.read(cx).text().to_string()).unwrap_or_default();
    read(cx, true, false, true, 108.0);
    let in_field = read(cx, true, false, true, 108.31);
    let kept = window.update(cx, |s, w, cx| s.task_search.read(cx).text() == typed && crate::input::typing(w)).unwrap_or(false);
    check("the guide shows with a text field focused, and the field keeps its text", in_field && kept && typed == "log");
    // A mouse press closes it, and so does the window going behind another one.
    click(cx, 640., 14.);
    let pressed = !window.update(cx, |s, _, _| s.guide_shown()).unwrap_or(true);
    read(cx, false, false, true, 109.0);
    read(cx, true, false, true, 110.0);
    let up = read(cx, true, false, true, 110.31);
    let behind = read(cx, true, false, false, 110.4);
    check("a mouse press closes the guide, and so does the window losing the keyboard", pressed && up && !behind);
    // The Settings switch: off, a hold shows nothing.
    read(cx, false, false, true, 111.0);
    let off = window
        .update(cx, |s, _, cx| {
            let before = s.preferences;
            s.preferences.show_guide = false;
            s.guide_read(true, false, true, 112.0, cx);
            s.guide_read(true, false, true, 112.5, cx);
            let off = !s.guide_shown();
            s.preferences = before;
            s.guide_read(false, false, true, 113.0, cx);
            s.task_search.update(cx, |i, cx| i.set_text("", cx));
            off
        })
        .unwrap_or(false);
    check("with the Settings switch off a hold shows no guide", off);
    let _ = fresh(cx);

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
    // A project that kept its own AGENTS.md gets the offer to add co:op's instructions, and the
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
        "a kept AGENTS.md gets the offer of co:op's instructions, and the change shows once asked for",
        offered == Some((true, false, false, None))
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
        "a conflicting fork's hold names the update, and an isolated fork's does not",
        conflict.merge_hold().is_some_and(|why| why.contains("Update it to the latest"))
            && isolated.merge_hold().is_some_and(|why| !why.contains("Update")),
    );
    // Fix with the agent hands a failed check to the fork's loop, which starts on it. Ask why puts a
    // stopped loop's last words in the fork's conversation and opens it. Forks of their own: the
    // self-test merged the simulated ones by now.
    let (fixed, asked) = window
        .update(cx, |s, _, cx| {
            let shared = s.shared().clone();
            let fork = |name: &str, error: &str| model::Fork { name: name.into(), state: "ready".into(), error: error.into(), ..Default::default() };
            let log = {
                let mut w = shared.world.lock().unwrap_or_else(|e| e.into_inner());
                let Some(p) = w.projects.iter_mut().find(|p| p.name == "ledger") else { return (false, false) };
                p.forks.extend([fork("check-fix", ""), fork("loop-stop", "iteration failed 5 times since the last success")]);
                demo::fork_log(&w, "ledger", "loop-stop")
            };
            let running = |name: &str| {
                let w = shared.world.lock().unwrap_or_else(|e| e.into_inner());
                w.project("ledger").and_then(|p| p.forks.iter().find(|f| f.name == name)).is_some_and(|f| f.running)
            };
            s.open_fork("ledger", "check-fix", cx);
            s.fix_check("ledger", "check-fix", "Project checks", "Failed after 26s, exit code 1", &["--- FAIL: TestExport".into()], cx);
            let fixed = running("check-fix") && s.tab == ui::Tab::Output;
            s.open_fork("ledger", "loop-stop", cx);
            s.tab = ui::Tab::Summary;
            s.ask_why_stopped("ledger", "loop-stop", "The loop stopped after 5 failed tries in a row.", &log, cx);
            let asked = model::loop_cause(&log).is_some_and(|cause| cause.contains("TestMonthView"))
                && s.tab == ui::Tab::Activity
                && s.fork_thread("ledger", "loop-stop").is_some_and(|t| !t.is_empty());
            if let Some(p) = shared.world.lock().unwrap_or_else(|e| e.into_inner()).projects.iter_mut().find(|p| p.name == "ledger") {
                p.forks.retain(|f| f.name != "check-fix" && f.name != "loop-stop");
            }
            (fixed, asked)
        })
        .unwrap_or((false, false));
    send(cx, vec![]);
    check("Fix with the agent starts the fork's loop on the failed check and shows its output", fixed);
    check("Ask why sends a stopped loop's last words to the fork's agent and opens the conversation", asked);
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
    // The setup task is filed for a project that got its first co:op files on this page, and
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
        "finishing a first setup files the setup task, and a project that had co:op files gets none",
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
    // Stop on the sandbox's line: the first press asks, the second stops the build.
    let stop_pressed = window
        .update(cx, |s, _, cx| {
            s.setup_stop_build(true, cx);
            let asked = s.setup.as_ref().is_some_and(|x| x.base.is_some()) && s.delete_waits(&Shell::setup_stop_key(true));
            s.setup_stop_build(true, cx);
            s.setup.as_ref().map(|x| (asked, x.base.is_none() && x.base_failed && x.base_stopped))
        })
        .ok()
        .flatten();
    send(cx, vec![]);
    snap(cx, "setup-build-stopped");
    check("Stop on a setup build asks once, then stops it and its line says so", stop_pressed == Some((true, true)));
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
    // The review opens on the groups; a file's content shows once it is pressed.
    let shown = window
        .update(cx, |s, _, cx| {
            let folded = s.setup.as_ref()?.open_rows().is_empty();
            probes::open_first_setup_file(s, cx)?;
            s.setup.as_ref().map(|s| (s.reviewing, folded && s.open_rows().len() > 10))
        })
        .ok()
        .flatten();
    // "Hide the files", on the Project files line.
    press_drawn(cx, "setup review").await;
    send(cx, vec![]);
    let hidden = window.update(cx, |s, _, _| s.setup.as_ref().map(|s| s.reviewing)).ok().flatten();
    if !(review.2 == Some(onboard::Step::Write) && shown == Some((true, true)) && hidden == Some(false)) {
        println!("setup review: stage {review:?}, shown {shown:?}, hidden {hidden:?}");
    }
    check("the files setup writes open folded under what they are for, and show their content once pressed, before they are written", review.2 == Some(onboard::Step::Write) && shown == Some((true, true)) && hidden == Some(false));
    // Pressed, not staged: the page moves down to the files, which open below the bottom edge.
    let _ = window.update(cx, |s, _, cx| s.setup_review(cx));
    // This window draws only when asked, and the page moves once the files are laid out: drawn
    // until it has, as a busy machine runs the move later.
    let page_y = |cx: &mut gpui::AsyncApp| window.update(cx, |s, _, _| f32::from(s.scroll("setup-page").handle.offset().y)).unwrap_or(0.);
    draw_until(any, cx, "the setup page moves to the files", |cx| page_y(cx) < 0.).await;
    let moved = window.update(cx, |s, _, cx| {
        let handle = s.scroll("setup-page").handle;
        let at = (f32::from(handle.offset().y), f32::from(handle.max_offset().y), s.setup.as_ref().map(|s| s.reviewing));
        handle.set_offset(Default::default());
        s.setup_review(cx);
        at
    }).ok();
    if !moved.is_some_and(|(y, max, open)| open == Some(true) && max > 0.0 && y < 0.0) { println!("      {moved:?}"); }
    check(
        "Review the files brings the file list into view",
        moved.is_some_and(|(y, max, open)| open == Some(true) && max > 0.0 && y < 0.0),
    );
    let prepare = stage(cx, "prepare");
    let ready = stage(cx, "ready");
    send(cx, vec![]);
    snap(cx, "setup-ready");
    check("written files leave the sandbox to build, and then the project opens", prepare.2 == Some(onboard::Step::Prepare) && ready.2 == Some(onboard::Step::Open));
    // Fetch the full history runs in the app, with no tab, listed in the background work, and the
    // Git line is whole once it ends. A fetch that failed for sign-in offers Fetch in a terminal.
    stage(cx, "shallow");
    let tabs = |cx: &mut gpui::AsyncApp| window.update(cx, |s, _, _| s.consoles.len()).unwrap_or(0);
    let before = tabs(cx);
    let pressed = press_drawn(cx, "setup fetch history").await;
    let listed = window.update(cx, |s, _, _| s.background_labels().iter().any(|l| l.starts_with("Full history · "))).unwrap_or(false);
    let ended = |cx: &mut gpui::AsyncApp| {
        window.update(cx, |s, _, _| s.history_fetch.as_ref().and_then(|op| op.state.lock().ok().and_then(|st| st.exit))).ok().flatten()
    };
    let whole = |cx: &mut gpui::AsyncApp| {
        window
            .update(cx, |s, _, _| {
                let said = [&s.toast, &s.toast_next].into_iter().flatten().any(|t| t.text.as_ref() == "Fetched the full history");
                said && s.setup.as_ref().and_then(|setup| setup.plan.as_ref()).is_some_and(|p| !p.history_unreadable)
            })
            .unwrap_or(false)
    };
    // The fetch's end is set on its thread before the app hears of it: wait for what the app says.
    let until = std::time::Instant::now() + Duration::from_secs(18);
    while !(ended(cx).is_some() && whole(cx)) && std::time::Instant::now() < until {
        send(cx, vec![]);
        cx.background_executor().timer(Duration::from_millis(50)).await;
    }
    let whole = whole(cx);
    let tabless = tabs(cx) == before;
    stage(cx, "shallow-auth");
    let offered = drawn_box(any, cx, "setup fetch in a terminal").await.is_some();
    if !(pressed && listed && whole && tabless && offered) {
        println!("      pressed {pressed}, listed {listed}, whole {whole}, tabless {tabless}, offered {offered}");
    }
    check(
        "Fetch the full history runs in the app with no terminal, and offers one after a sign-in failure",
        pressed && listed && whole && tabless && offered,
    );
    let _ = window.update(cx, |s, _, cx| {
        s.history_fetch = None;
        s.toast = None;
        cx.notify();
    });
    // A second project's setup keeps the rail with the other projects, and Back leaves the page.
    let add = stage(cx, "add");
    send(cx, vec![]);
    snap(cx, "setup-add");
    // The open page's sidebar row is filled beside its title, against the rail's own fill above
    // the logo. The page rows are 34 points apart.
    let page_fill = |cx: &mut gpui::AsyncApp| {
        let page = window.update(cx, |s, _, _| s.page).ok()?;
        let y = 110. + 34. * Page::ALL.iter().position(|p| *p == page)? as f32;
        let image = cx.update_window(any, |_, window, cx| {
            window.draw(cx).clear(cx);
            capture(window)
        });
        image.ok().and_then(Result::ok).map(|i| {
            let scale = i.width() as f32 / 1440.;
            let at = |x: f32, y: f32| *i.get_pixel((x * scale) as u32, (y * scale) as u32);
            at(125., y) != at(125., 40.)
        })
    };
    let (row, page_lit) = (window.update(cx, |s, _, _| {
        let shared = s.shared().clone();
        let w = shared.world.lock().unwrap_or_else(|e| e.into_inner());
        s.setup_row(&w).map(str::to_string)
    }).ok().flatten(), page_fill(cx));
    let _ = window.update(cx, |s, _, cx| s.setup_close(cx));
    send(cx, vec![]);
    let closed = window.update(cx, |s, _, _| s.setup.is_none()).unwrap_or(false);
    let (gone, page_back) = (window.update(cx, |s, _, _| {
        let shared = s.shared().clone();
        let w = shared.world.lock().unwrap_or_else(|e| e.into_inner());
        s.setup_row(&w).is_none()
    }).unwrap_or(false), page_fill(cx));
    check(
        "another project's setup keeps the rail, a first one has none, and Back closes it",
        add == (false, false, Some(onboard::Step::Write)) && first.1 && ready.1 && closed,
    );
    check(
        "the folder being set up is the selected sidebar row, no page is, and the row goes with the setup",
        row.as_deref() == Some("acme-api") && page_lit == Some(false) && gone && page_back == Some(true),
    );
    // New project: Create waits for a name and a place the person chose, refuses a path for a
    // name, offers to open a folder that holds files, makes nothing in the demo, and leaving the
    // page closes the form.
    stage(cx, "new-project");
    send(cx, vec![]);
    snap(cx, "new-project");
    let empty = window.update(cx, |s, _, cx| s.new_project.as_ref().map(|f| f.target(cx).err())).ok().flatten().flatten();
    let pathlike = window
        .update(cx, |s, _, cx| {
            let form = s.new_project.as_ref()?;
            form.name.clone().update(cx, |i, cx| i.set_text("../elsewhere", cx));
            form.target(cx).err()
        })
        .ok()
        .flatten();
    stage(cx, "new-project-exists");
    let exists = window.update(cx, |s, _, cx| s.new_project.as_ref().and_then(|f| f.target(cx).ok()).map(|(_, found)| found)).ok().flatten();
    stage(cx, "new-project-ready");
    let _ = window.update(cx, |s, _, cx| s.new_project_create(cx));
    let kept = window.update(cx, |s, _, _| s.new_project.is_some() && s.setup.is_none()).unwrap_or(false);
    let _ = window.update(cx, |s, _, cx| s.go(Page::Overview, cx));
    let left = window.update(cx, |s, _, _| s.new_project.is_none()).unwrap_or(false);
    check(
        "New project needs a name and a chosen place, refuses a path, offers an existing folder, makes nothing in the demo",
        empty == Some("Type the project’s name.")
            && pathlike.is_some()
            && exists == Some(onboard::Found::Holds)
            && !std::path::Path::new("/Users/you/Projects/recipe-box").exists()
            && kept
            && left,
    );
    // Clone from a URL: a local address is refused with a reason, the folder takes the
    // repository's name, the demo copies nothing, a running copy stops only on a second press,
    // and leaving waits for Stop.
    stage(cx, "clone-refused");
    let refused = window.update(cx, |s, _, cx| s.new_project.as_ref().and_then(|f| f.refusal(cx))).ok().flatten();
    stage(cx, "clone-ready");
    let named = window.update(cx, |s, _, cx| s.new_project.as_ref().and_then(|f| f.target(cx).ok()).map(|(p, _)| p)).ok().flatten();
    let _ = window.update(cx, |s, _, cx| s.new_project_clone(cx));
    let idle = window.update(cx, |s, _, _| s.new_project.as_ref().is_some_and(|f| f.cloning.is_none())).unwrap_or(false);
    stage(cx, "clone-running");
    let _ = window.update(cx, |s, _, cx| s.clone_stop(cx));
    let asked = window.update(cx, |s, _, _| s.new_project.as_ref().and_then(|f| f.cloning.as_ref()).map(|c| c.stop.load(std::sync::atomic::Ordering::Relaxed))).ok().flatten();
    let _ = window.update(cx, |s, _, cx| s.clone_stop(cx));
    let stopped = window.update(cx, |s, _, _| s.new_project.as_ref().and_then(|f| f.cloning.as_ref()).map(|c| c.stop.load(std::sync::atomic::Ordering::Relaxed))).ok().flatten();
    let _ = window.update(cx, |s, _, cx| s.go(Page::Overview, cx));
    check(
        "Clone from a URL refuses a local address, names the folder after the repository, copies nothing in the demo, and stops on a second press",
        refused == Some(crate::git::CLONE_ONLY)
            && named.as_deref() == Some(std::path::Path::new("/Users/you/Projects/recipe-box"))
            && idle
            && !std::path::Path::new("/Users/you/Projects/recipe-box").exists()
            && asked == Some(false)
            && stopped == Some(true),
    );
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
    println!("{}", if failed == 0 { "all checks passed".to_string() } else { format!("{failed} checks failed") });
    failed == 0
}
