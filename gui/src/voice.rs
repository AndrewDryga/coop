//! Dictating a message: the microphone and the Mac's own speech recognition, on the device
//! only. Nothing is recorded to a file and no audio leaves this Mac: a Mac that cannot
//! recognize speech on the device gets no dictation. One session at a time, tied to the
//! conversation it was started in; what it hears is put in that conversation's message once,
//! when the person stops it, and stays theirs to edit and send.
use std::sync::atomic::{AtomicU8, Ordering};
use std::sync::mpsc::{Receiver, RecvTimeoutError, Sender, channel};
use std::sync::{Arc, Mutex};
use std::time::{Duration, Instant};

use gpui::{Context, Div, div, prelude::*, px};

use crate::controls::{ButtonSize, ClippedLabel, action, disabled, menu_row, quiet_link};
use crate::glyph::Glyph;
use crate::pieces::{MenuGap, icon, menu_card, menu_head};
use crate::theme::{self, Typeset};
use crate::ui::{Shell, Tipped};

/// The microphone the person chose in Settings, by the id the Mac gives it. None is the Mac's
/// default input. Kept per Mac, in the state folder: another Mac has other microphones.
static CHOSEN: Mutex<Option<Option<String>>> = Mutex::new(None);

fn mic_file() -> std::path::PathBuf {
    crate::live::state_dir().join("microphone")
}

pub fn chosen_mic() -> Option<String> {
    let mut chosen = CHOSEN.lock().unwrap_or_else(|e| e.into_inner());
    chosen
        .get_or_insert_with(|| std::fs::read_to_string(mic_file()).ok().map(|id| id.trim().to_string()).filter(|id| !id.is_empty()))
        .clone()
}

/// Chooses a microphone for the next dictation, or the Mac's default with None.
pub fn choose_mic(id: Option<String>) -> std::io::Result<()> {
    *CHOSEN.lock().unwrap_or_else(|e| e.into_inner()) = Some(id.clone());
    let file = mic_file();
    match id {
        Some(id) => {
            if let Some(dir) = file.parent() {
                std::fs::create_dir_all(dir)?;
            }
            crate::files::replace(&file, &id)
        }
        None => match std::fs::remove_file(&file) {
            Err(e) if e.kind() != std::io::ErrorKind::NotFound => Err(e),
            _ => Ok(()),
        },
    }
}

/// The microphones this Mac has, as (id, name), read again every two seconds at most. Empty
/// where dictation is not possible, so a simulated window never names the person's devices.
pub fn mics() -> Vec<(String, String)> {
    static SEEN: Mutex<Option<(Instant, Vec<(String, String)>)>> = Mutex::new(None);
    if !native::possible() {
        return Vec::new();
    }
    let mut seen = SEEN.lock().unwrap_or_else(|e| e.into_inner());
    match &*seen {
        Some((at, list)) if at.elapsed() < Duration::from_secs(2) => list.clone(),
        _ => {
            // AVAudioEngine makes a private aggregate device of its own while it runs: not a microphone.
            let list: Vec<(String, String)> = native::mics().into_iter().filter(|(_, name)| !name.starts_with("CADefaultDeviceAggregate")).collect();
            *seen = Some((Instant::now(), list.clone()));
            list
        }
    }
}

/// What a recognizer reports. The sentences are the app's own.
#[derive(Clone, Debug, PartialEq)]
pub enum Heard {
    /// The microphone is on and the recognizer is listening. Until then nothing said is heard.
    Ready,
    /// The microphone it listens to, by the name the Mac gives it.
    Mic(String),
    /// How loud the microphone is now, 0 to 1: proof that sound arrives, or does not.
    Level(f32),
    /// What it has so far. Shown beside the controls, never put in the message.
    Partial(String),
    /// The whole transcript, once, after Stop.
    Final(String),
    /// It could not start or it stopped by itself: why.
    Failed(String),
    /// macOS refuses this permission to co:op. Only the person can turn it on, in System Settings.
    Off(Access),
}

/// A macOS permission dictation needs.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Access {
    Speech,
    Microphone,
}

impl Access {
    fn says(self) -> &'static str {
        match self {
            Access::Speech => "Speech recognition is off for co:op",
            Access::Microphone => "The microphone is off for co:op",
        }
    }

    /// The pane of System Settings that holds this permission's switch.
    fn settings(self) -> &'static str {
        match self {
            Access::Speech => "x-apple.systempreferences:com.apple.preference.security?Privacy_SpeechRecognition",
            Access::Microphone => "x-apple.systempreferences:com.apple.preference.security?Privacy_Microphone",
        }
    }
}

enum Cmd {
    Stop,
    Cancel,
}

/// A running recognizer. Dropping it cancels.
pub struct Ear(Sender<Cmd>);

impl Ear {
    /// No more audio: the transcript follows as `Heard::Final`.
    pub fn stop(&self) {
        let _ = self.0.send(Cmd::Stop);
    }

    /// Ends it. Nothing more is reported.
    pub fn cancel(&self) {
        let _ = self.0.send(Cmd::Cancel);
    }
}

pub type Tell = Arc<dyn Fn(Heard) + Send + Sync>;

/// A recognizer a test drives by hand: what the window told it, and the way to answer.
#[derive(Default)]
pub struct Fake {
    pub tell: Mutex<Option<Tell>>,
    cmds: Mutex<Option<Receiver<Cmd>>>,
    /// Why the next start is refused, as a missing permission would.
    pub refuse: Mutex<Option<String>>,
    pub started: std::sync::atomic::AtomicUsize,
}

impl Fake {
    fn listen(&self, tell: Tell) -> Result<Ear, String> {
        if let Some(why) = self.refuse.lock().unwrap().clone() {
            return Err(why);
        }
        let (tx, rx) = channel();
        *self.tell.lock().unwrap() = Some(tell);
        *self.cmds.lock().unwrap() = Some(rx);
        self.started.fetch_add(1, Ordering::Relaxed);
        Ok(Ear(tx))
    }

    pub fn hear(&self, heard: Heard) {
        let tell = self.tell.lock().unwrap().clone();
        if let Some(tell) = tell {
            tell(heard);
        }
    }

    /// What the window asked of the last recognizer since the last call: "stop", "cancel".
    pub fn asked(&self) -> Vec<&'static str> {
        let cmds = self.cmds.lock().unwrap();
        let Some(rx) = cmds.as_ref() else { return Vec::new() };
        let mut asked = Vec::new();
        loop {
            match rx.try_recv() {
                Ok(Cmd::Stop) => asked.push("stop"),
                Ok(Cmd::Cancel) => asked.push("cancel"),
                // The window let go of it, which cancels.
                Err(std::sync::mpsc::TryRecvError::Disconnected) => {
                    asked.push("dropped");
                    break;
                }
                Err(std::sync::mpsc::TryRecvError::Empty) => break,
            }
        }
        asked
    }
}

#[derive(Clone, Copy, PartialEq, Debug)]
pub enum Stage {
    /// The Mac is asking for permission or starting the microphone: nothing is heard yet.
    Starting,
    Listening,
    /// Stop was pressed: the transcript is on its way.
    Finishing,
}

/// How long a dictation must have listened before a silent microphone is worth saying.
const SILENT_TRY: Duration = Duration::from_secs(4);

/// The one dictation in progress.
pub struct Session {
    pub id: u64,
    /// Which message box: 0 the open task's, 1 the Super Agent's, 2 the open fork's.
    pub slot: u8,
    /// The conversation it was started in, as its draft is keyed.
    pub target: String,
    pub stage: Stage,
    pub partial: String,
    /// The microphone's name, how loud it is now, and whether any sound came from it at all.
    pub mic: String,
    pub level: f32,
    pub loud: bool,
    /// The words it has typed into the message so far: where they start and what they are.
    typed: Option<(usize, String)>,
    /// The selection the first words replaced, put back when the dictation is cancelled.
    replaced: String,
    since: Instant,
    ear: Ear,
}

/// The level under which a microphone counts as silent: its own noise, not a voice.
const QUIET_LEVEL: f32 = 0.01;

/// How long the transcript may take after Stop before what was heard so far is used.
const FINISH_WAIT: Duration = Duration::from_secs(5);

/// The text to insert for a transcript: itself, after a space when it follows a word.
pub fn spaced(before: &str, heard: &str) -> String {
    let heard = heard.trim();
    match before.chars().last() {
        Some(last) if !last.is_whitespace() && !heard.is_empty() => format!(" {heard}"),
        _ => heard.to_string(),
    }
}

impl Shell {
    /// The message box of a slot and the conversation it writes to now.
    fn voice_target(&self, slot: u8) -> Option<(gpui::Entity<crate::input::TextInput>, String)> {
        use crate::queue::To;
        match slot {
            0 => self.task.clone().map(|(project, id)| (self.thread_input.clone(), self.queues.draft_key(&To::Task(project, id)))),
            1 => self.agent_open.clone().map(|project| (self.agent_input.clone(), self.queues.draft_key(&To::Agent(project)))),
            2 => match self.landing.clone() {
                Some(crate::ui::Landing::Fork { project, name }) => Some((self.fork_input.clone(), self.queues.draft_key(&To::Fork(project, name)))),
                _ => None,
            },
            // A form's field, while the form is open.
            3 => self.auto_review_open.then(|| (self.review_ask.clone(), "review-ask".to_string())),
            4 => (self.run_menu == Some("review")).then(|| (self.review_note.clone(), "review-note".to_string())),
            5..=7 => self.creating.then(|| (self.create_inputs[slot as usize - 4].clone(), format!("create-{slot}"))),
            // A comment on lines of a diff.
            8 => Some((self.comment_input.clone(), "comment".to_string())),
            // A commit message, and a pull request's summary, while their forms are open.
            9 => self.checkout.as_ref().map(|r| (r.message().clone(), "commit-message".to_string())),
            10 => self.pull_request.as_ref().map(|f| (f.summary.clone(), "pr-summary".to_string())),
            // The New task form's title and its next subtask.
            11 => self.creating.then(|| (self.create_inputs[0].clone(), "create-title".to_string())),
            12 => self.creating.then(|| (self.subtask_input.clone(), "create-subtask".to_string())),
            // The instructions of a preset's open row.
            16 => self.on_preset().then(|| self.presets.dictates()).flatten(),
            // The open skill's line and its instructions.
            13 | 14 => self.loadout.skill.as_ref().and_then(|f| f.dictates(slot == 14)),
            _ => None,
        }
    }

    /// Reads the modifiers for the dictation key, Option alone. See `OptionKey`.
    pub(crate) fn voice_key_poll(&mut self, window: &mut gpui::Window, cx: &mut Context<Self>) {
        static WARM: std::sync::Once = std::sync::Once::new();
        WARM.call_once(native::warm);
        let m = window.modifiers();
        let ask = if window.is_window_active() {
            self.voice_key.read(m.alt, m.control || m.shift || m.platform || m.function, self.voice.as_ref().is_some_and(|v| v.stage != Stage::Finishing), crate::model::now())
        } else {
            self.voice_key.spoil()
        };
        self.voice_ask(ask, window, cx);
    }

    /// A key or a mouse press while Option is down: that Option is not for dictation.
    pub(crate) fn voice_key_spoil(&mut self, window: &mut gpui::Window, cx: &mut Context<Self>) {
        let ask = self.voice_key.spoil();
        self.voice_ask(ask, window, cx);
    }

    fn voice_ask(&mut self, ask: Ask, window: &mut gpui::Window, cx: &mut Context<Self>) {
        match ask {
            Ask::Nothing => {}
            Ask::Stop => self.voice_stop(cx),
            Ask::Start => {
                if self.voice_fake.is_none() && !native::possible() {
                    return;
                }
                if let Some(slot) = self.voice_slot_now(window, cx) {
                    self.voice_start(slot, cx);
                    // The key gives no click to hear: a sound says when to speak.
                    self.voice_chime = self.voice.is_some();
                }
            }
        }
    }

    /// Where the dictation key types: the field with the keyboard when it takes dictation, else
    /// the open conversation's message box, which then gets the keyboard.
    fn voice_slot_now(&mut self, window: &mut gpui::Window, cx: &mut Context<Self>) -> Option<u8> {
        let focused = |this: &Self, slot: u8, window: &gpui::Window, cx: &gpui::App| {
            this.voice_target(slot).is_some_and(|(field, _)| gpui::Focusable::focus_handle(field.read(cx), cx).is_focused(window))
        };
        if let Some(slot) = (0..=16u8).find(|slot| focused(self, *slot, window, cx)) {
            return Some(slot);
        }
        // Typing somewhere dictation does not go, such as a secret's value: nothing starts.
        if crate::input::typing(window) {
            return None;
        }
        let slot = [1u8, 2, 0].into_iter().find(|slot| self.voice_target(*slot).is_some())?;
        let (field, _) = self.voice_target(slot)?;
        let handle = gpui::Focusable::focus_handle(field.read(cx), cx);
        window.focus(&handle, cx);
        Some(slot)
    }

    /// Starts dictating into a slot's message. The Mac asks for the microphone and for speech
    /// recognition here, the first time, and nowhere earlier.
    pub fn voice_start(&mut self, slot: u8, cx: &mut Context<Self>) {
        self.voice_end(cx);
        self.voice_chime = false;
        self.voice_off = None;
        let Some((_, target)) = self.voice_target(slot) else { return };
        let (tx, rx) = async_channel::unbounded::<Heard>();
        let tell: Tell = Arc::new(move |heard| {
            let _ = tx.try_send(heard);
        });
        let ear = match &self.voice_fake {
            Some(fake) => fake.listen(tell),
            None => native::listen(tell, chosen_mic()),
        };
        let ear = match ear {
            Ok(ear) => ear,
            Err(why) => return self.warn(why, cx),
        };
        self.voice_seq += 1;
        let id = self.voice_seq;
        self.voice = Some(Session { id, slot, target, stage: Stage::Starting, partial: String::new(), mic: String::new(), level: 0., loud: false, typed: None, replaced: String::new(), since: Instant::now(), ear });
        // What it hears, in order. A session that ended hears nothing more: its id is gone.
        cx.spawn(async move |this, cx| {
            while let Ok(heard) = rx.recv().await {
                let last = !matches!(heard, Heard::Partial(_) | Heard::Ready | Heard::Mic(_) | Heard::Level(_));
                if this.update(cx, |this, cx| this.voice_heard(id, heard, cx)).is_err() || last {
                    break;
                }
            }
        })
        .detach();
        // Its conversation may close under it, and a transcript may never come.
        cx.spawn(async move |this, cx| {
            loop {
                cx.background_executor().timer(Duration::from_millis(250)).await;
                if !this.update(cx, |this, cx| this.voice_watch(id, cx)).unwrap_or(false) {
                    break;
                }
            }
        })
        .detach();
        cx.notify();
    }

    /// Stop: no more audio. The words stay, and the last ones arrive with the transcript.
    pub fn voice_stop(&mut self, cx: &mut Context<Self>) {
        // Before it listens there is nothing to keep.
        if self.voice.as_ref().is_some_and(|v| v.stage == Stage::Starting) {
            return self.voice_cancel(cx);
        }
        if let Some(voice) = self.voice.as_mut().filter(|v| v.stage == Stage::Listening) {
            voice.stage = Stage::Finishing;
            voice.since = Instant::now();
            voice.ear.stop();
            cx.notify();
        }
    }

    /// Cancel: the session ends and the words it typed are taken out again.
    pub fn voice_cancel(&mut self, cx: &mut Context<Self>) {
        if let Some((start, was)) = self.voice.as_mut().and_then(|v| v.typed.take()) {
            let replaced = self.voice.as_mut().map(|v| std::mem::take(&mut v.replaced)).unwrap_or_default();
            let field = self.voice.as_ref().and_then(|v| self.voice_target(v.slot).filter(|(_, target)| *target == v.target));
            if let Some((field, _)) = field {
                field.update(cx, |field, cx| {
                    if field.text().get(start..start + was.len()) == Some(was.as_str()) {
                        field.select(start..start + was.len(), cx);
                        field.revise(&replaced, cx);
                    }
                });
            }
        }
        self.voice_end(cx);
    }

    /// Ends the session and leaves the message as it is.
    fn voice_end(&mut self, cx: &mut Context<Self>) {
        if let Some(voice) = self.voice.take() {
            voice.ear.cancel();
            cx.notify();
        }
    }

    /// Types what was heard so far into the message, in place of what it typed before. The
    /// recognizer revises its words as it hears more, so the whole of it is replaced each time.
    /// False when the person changed those words meanwhile: the dictation is then over.
    fn voice_type(&mut self, heard: &str, cx: &mut Context<Self>) -> bool {
        let Some(voice) = self.voice.as_ref() else { return false };
        let Some((field, _)) = self.voice_target(voice.slot).filter(|(_, target)| *target == voice.target) else { return false };
        let typed = voice.typed.clone();
        if typed.is_none() && heard.trim().is_empty() {
            return true;
        }
        let mut gone = String::new();
        let next = field.update(cx, |field, cx| {
            let start = match &typed {
                Some((start, was)) => {
                    if field.text().get(*start..*start + was.len()) != Some(was.as_str()) {
                        return None;
                    }
                    field.select(*start..*start + was.len(), cx);
                    *start
                }
                None => {
                    // A selection is replaced by the first words, as typing would.
                    gone = field.selected();
                    field.insert("", cx);
                    field.caret()
                }
            };
            let before = field.text().get(..start).unwrap_or("").to_string();
            field.revise(&spaced(&before, heard), cx);
            let all = field.text();
            Some((start, all.get(start..field.caret()).unwrap_or("").to_string()))
        });
        match next {
            Some(next) => {
                if let Some(voice) = self.voice.as_mut() {
                    if voice.typed.is_none() {
                        voice.replaced = gone;
                    }
                    voice.typed = Some(next);
                }
                true
            }
            None => {
                self.voice_end(cx);
                false
            }
        }
    }

    fn voice_heard(&mut self, id: u64, heard: Heard, cx: &mut Context<Self>) {
        // A late word from a session that was cancelled or replaced.
        if self.voice.as_ref().is_none_or(|v| v.id != id) {
            return;
        }
        match heard {
            Heard::Ready => {
                if let Some(voice) = self.voice.as_mut().filter(|v| v.stage == Stage::Starting) {
                    if self.voice_fake.is_none() {
                        crate::diagnostics::note("", "Dictation: microphone on", voice.since.elapsed().as_secs_f64(), "");
                    }
                    voice.stage = Stage::Listening;
                    voice.since = Instant::now();
                    if std::mem::take(&mut self.voice_chime) && self.voice_fake.is_none() {
                        native::chime();
                    }
                }
                cx.notify();
            }
            Heard::Mic(name) => {
                if let Some(voice) = self.voice.as_mut() {
                    voice.mic = name;
                }
                cx.notify();
            }
            Heard::Level(level) => {
                if let Some(voice) = self.voice.as_mut() {
                    voice.level = level;
                    voice.loud |= level > QUIET_LEVEL;
                }
                cx.notify();
            }
            // Words before it was ready belong to nothing.
            Heard::Partial(_) | Heard::Final(_) if self.voice.as_ref().is_some_and(|v| v.stage == Stage::Starting) => {}
            Heard::Partial(text) => {
                if let Some(voice) = self.voice.as_mut() {
                    voice.partial = text.clone();
                }
                self.voice_type(&text, cx);
                cx.notify();
            }
            // A transcript nobody asked for yet is only what was heard so far.
            Heard::Final(text) if self.voice.as_ref().is_some_and(|v| v.stage == Stage::Listening) => {
                if let Some(voice) = self.voice.as_mut() {
                    voice.partial = text.clone();
                }
                if self.voice_type(&text, cx) {
                    self.voice_stop(cx);
                    self.voice_finish(id, cx);
                }
            }
            Heard::Final(text) => {
                if let Some(voice) = self.voice.as_mut() {
                    voice.partial = text.clone();
                }
                if self.voice_type(&text, cx) {
                    self.voice_finish(id, cx);
                }
            }
            Heard::Failed(why) => {
                // The words typed so far stay: they are the person's now.
                self.voice_end(cx);
                self.warn(why, cx);
            }
            Heard::Off(access) => {
                // macOS asks once. After a refusal only its own switch turns it on, so the
                // message box offers that switch and no alert.
                let slot = self.voice.as_ref().map(|v| v.slot);
                self.voice_end(cx);
                self.voice_off = slot.map(|slot| (slot, access));
                cx.notify();
            }
        }
    }

    /// Ends the session. Its words are in the message already; one that heard none says why.
    fn voice_finish(&mut self, id: u64, cx: &mut Context<Self>) {
        let Some(voice) = self.voice.take_if(|v| v.id == id) else { return };
        voice.ear.cancel();
        let heard = voice.partial.trim().to_string();
        cx.notify();
        if heard.is_empty() {
            // A dictation with no words is most often a press by mistake or a change of mind: it
            // ends without a word. Only a microphone that stayed silent through a real try is
            // worth a line, and a plain one: the person can fix it in Settings.
            let from = if voice.mic.is_empty() { "the microphone".to_string() } else { voice.mic.clone() };
            return if self.voice_fake.is_some() {
                self.say("Nothing was heard.", cx)
            } else if !voice.loud && voice.since.elapsed() >= SILENT_TRY {
                self.say(format!("No sound came from {from}. Choose a microphone in Settings."), cx)
            };
        }
    }

    /// The session's upkeep, four times a second. False once it is over.
    fn voice_watch(&mut self, id: u64, cx: &mut Context<Self>) -> bool {
        let Some(voice) = self.voice.as_ref().filter(|v| v.id == id) else { return false };
        let (slot, stage, waited) = (voice.slot, voice.stage, voice.since.elapsed());
        let here = self.voice_target(slot).is_some_and(|(_, target)| target == self.voice.as_ref().map_or("", |v| v.target.as_str()));
        if !here {
            self.voice_end(cx);
            self.say("Dictation stopped: its conversation was closed.", cx);
            return false;
        }
        if stage == Stage::Finishing && waited > FINISH_WAIT {
            self.voice_finish(id, cx);
            return false;
        }
        true
    }
}

/// The microphone drawn in one colour, with its lower part, as far up as the level reaches, drawn
/// again in the accent colour.
fn level_mic(base: gpui::Hsla, level: f32) -> Div {
    let size = theme::ICON_MD;
    div()
        .relative()
        .flex_none()
        .size(px(size))
        .child(icon(Glyph::Mic, size, base))
        .child(div().absolute().left_0().bottom_0().w(px(size)).h(px(size * level)).overflow_hidden().child(div().absolute().left_0().bottom_0().child(icon(Glyph::Mic, size, theme::amber()))))
}

/// A text area with its microphone in the bottom left corner, where a message box has it. The
/// area is made with `TextInput::dictated`, which keeps that corner free of text.
pub fn inside(field: impl IntoElement, mic: Option<Div>) -> Div {
    div().relative().child(field).children(mic.map(|mic| div().absolute().left(px(theme::SPACE_4)).bottom(px(theme::SPACE_4)).child(mic)))
}

/// What a message box shows for dictation: one microphone. Grey, it starts dictation. Lit, it
/// is listening, fills with the microphone's level, and a click stops it.
pub fn tools(shell: &Shell, slot: u8, cx: &mut Context<Shell>) -> Option<Div> {
    if shell.voice_fake.is_none() && !native::possible() {
        return None;
    }
    let row = div().flex().items_center().gap(px(theme::SPACE_8)).min_w_0();
    let mic = action(("voice-start", slot as usize)).size(px(theme::HEIGHT_REGULAR)).flex().flex_none().items_center().justify_center().rounded(px(theme::RADIUS_8));
    // A session that only waits for its last words looks stopped, and a press starts the next.
    Some(match shell.voice.as_ref().filter(|v| v.stage != Stage::Finishing) {
        Some(voice) if voice.slot == slot => {
            let listening = voice.stage == Stage::Listening;
            // How loud the microphone is now fills the icon from its foot, in the accent colour.
            let level = if listening { (voice.level * 6.).clamp(0., 1.) } else { 0. };
            let from = if voice.mic.is_empty() { "the microphone".to_string() } else { voice.mic.clone() };
            let says = match voice.stage {
                Stage::Starting => "Starting the microphone…".to_string(),
                Stage::Listening => format!("Stops listening to {from} and keeps the words it typed. Escape takes them out again.\u{a0}\u{a0}⌥"),
                Stage::Finishing => "Finishing the last words…".to_string(),
            };
            row.child(
                mic.bg(theme::alpha(theme::amber(), 0.16))
                    .child(level_mic(if listening { theme::text() } else { theme::muted() }, level))
                    .tipped(&says)
                    .on_click(cx.listener(|this, _, _, cx| this.voice_stop(cx))),
            )
        }
        Some(_) => row.child(disabled(mic, "Dictation is running in another message.").child(icon(Glyph::Mic, theme::ICON_MD, theme::text_disabled()))),
        None if shell.voice_off.is_some_and(|(at, _)| at == slot) => {
            let access = shell.voice_off.map(|(_, access)| access).unwrap_or(Access::Speech);
            row.child(
                mic.hover(|s| s.bg(theme::wash_hover()))
                    .child(icon(Glyph::Mic, theme::ICON_MD, theme::attention()))
                    .tipped("Tries dictation again.")
                    .on_click(cx.listener(move |this, _, _, cx| this.voice_start(slot, cx))),
            )
            .child(div().min_w_0().type_sm().text_color(theme::muted()).clipped(access.says()))
            .child(
                ButtonSize::SMALL
                    .button(("voice-settings", slot as usize), "Open Settings", false)
                    .tipped("Opens the switch in System Settings. Turn co:op on there, then press the microphone again. macOS may ask to reopen co:op.")
                    .on_click(cx.listener(move |_, _, _, cx| cx.open_url(access.settings()))),
            )
            .child(
                quiet_link(("voice-off-hide", slot as usize), "Hide", ButtonSize::SMALL).on_click(cx.listener(|this, _, _, cx| {
                    this.voice_off = None;
                    cx.notify();
                })),
            )
        }
        None => {
            let menu = mic_menu(slot);
            let open = shell.run_menu == Some(menu);
            row.child(
                div()
                    .relative()
                    .flex_none()
                    .child(
                        mic.hover(|s| s.bg(theme::wash_hover()))
                            .when(open, |d| d.bg(theme::wash_control_hover()))
                            .child(icon(Glyph::Mic, theme::ICON_MD, theme::muted()))
                            .tipped("Dictate, on this Mac only\u{a0}\u{a0}⌥ ⌥ or hold ⌥")
                            .on_click(cx.listener(move |this, _, _, cx| this.voice_start(slot, cx)))
                            .on_mouse_down(
                                gpui::MouseButton::Right,
                                cx.listener(move |this, _, _, cx| {
                                    cx.stop_propagation();
                                    // The review comment box is a menu itself: opening this one would close it.
                                    if slot == 4 {
                                        return;
                                    }
                                    this.run_menu = if this.run_menu == Some(menu) { None } else { Some(menu) };
                                    cx.notify();
                                }),
                            ),
                    )
                    // Above the card or drawer the icon sits in, like their own picker menus.
                    .when(open, |d| d.child(gpui::deferred(mic_choices(shell.voice_fake.is_some(), true, cx)).with_priority(2))),
            )
        }
    })
}

/// How short a press of Option is a tap, how close two taps are a double tap, and how long
/// Option is held alone before it is push-to-talk, in seconds.
const TAP: f64 = 0.22;
const PAIR: f64 = 0.45;
const HOLD: f64 = 0.25;

/// What the Option key asks of dictation.
#[derive(Clone, Copy, PartialEq, Debug)]
pub enum Ask {
    Nothing,
    Start,
    Stop,
}

/// Option alone as the dictation key: two taps start it, one tap stops it, and holding it talks
/// until it is let go. Any other key, modifier or mouse press while it is down makes that press
/// an ordinary Option, so Option-arrow and Option-click never dictate.
#[derive(Clone, Copy, Default, Debug)]
pub struct OptionKey {
    down: Option<f64>,
    spoiled: bool,
    tapped: Option<f64>,
    holding: bool,
}

impl OptionKey {
    /// The modifiers as they are at `now`: `alt` is down, `others` says another modifier is, and
    /// `listening` that a dictation runs.
    pub fn read(&mut self, alt: bool, others: bool, listening: bool, now: f64) -> Ask {
        if alt && others {
            // Option pressed while another modifier was down is a shortcut until Option is let go,
            // also when the other one is let go first.
            self.down.get_or_insert(now);
            return self.spoil();
        }
        if alt {
            let since = *self.down.get_or_insert(now);
            if !self.spoiled && !self.holding && !listening && now - since >= HOLD {
                self.holding = true;
                self.tapped = None;
                return Ask::Start;
            }
            return Ask::Nothing;
        }
        let Some(since) = self.down.take() else { return Ask::Nothing };
        let spoiled = std::mem::take(&mut self.spoiled);
        if std::mem::take(&mut self.holding) {
            return Ask::Stop;
        }
        if spoiled {
            self.tapped = None;
            return Ask::Nothing;
        }
        if listening {
            self.tapped = None;
            return Ask::Stop;
        }
        if now - since < TAP {
            if self.tapped.take().is_some_and(|at| now - at <= PAIR) {
                return Ask::Start;
            }
            self.tapped = Some(now);
        }
        Ask::Nothing
    }

    /// A key or a mouse press, or the window going behind another: this press of Option is not
    /// for dictation, and a push-to-talk under way ends.
    pub fn spoil(&mut self) -> Ask {
        self.tapped = None;
        if self.down.is_some() {
            self.spoiled = true;
        }
        if std::mem::take(&mut self.holding) { Ask::Stop } else { Ask::Nothing }
    }

    /// Whether Option is down in a press that may still become push-to-talk, or is one: the
    /// window asks the modifiers again soon.
    pub fn waits(&self) -> bool {
        self.down.is_some() && !self.spoiled
    }
}

/// What was said so far, from a recognizer that starts its transcript over after each pause: the
/// utterances already ended, and the one being spoken.
#[derive(Default)]
struct Said {
    ended: String,
    now: String,
    /// The last report was empty: the recognizer may start over with any words next.
    paused: bool,
}

impl Said {
    /// The whole transcript after the recognizer reports `text`. A report that is much shorter
    /// than the last one, or that starts with another word and is shorter or follows an empty
    /// report, is a new utterance: the last one ended and is kept. A revision of the same utterance replaces it. An empty report changes
    /// nothing, so a pause never takes words away.
    fn hear(&mut self, text: &str) -> String {
        let text = text.trim();
        if !text.is_empty() {
            let (was, is) = (self.now.chars().count(), text.chars().count());
            let first = |s: &str| s.split_whitespace().next().unwrap_or_default().to_lowercase();
            let another = first(text) != first(&self.now);
            if was > 0 && (is * 2 < was || (another && (is < was || self.paused))) {
                if !self.ended.is_empty() {
                    self.ended.push(' ');
                }
                self.ended.push_str(&self.now);
            }
            self.now = text.to_string();
        }
        self.paused = text.is_empty();
        self.all()
    }

    fn all(&self) -> String {
        match (self.ended.is_empty(), self.now.is_empty()) {
            (true, _) => self.now.clone(),
            (false, true) => self.ended.clone(),
            (false, false) => format!("{} {}", self.ended, self.now),
        }
    }
}

/// The menu of one message box's microphone icon.
fn mic_menu(slot: u8) -> &'static str {
    match slot {
        0 => "mic-menu-0",
        1 => "mic-menu-1",
        2 => "mic-menu-2",
        _ => "mic-menu",
    }
}

/// The microphones to dictate from, above the icon: the Mac's default input and each one it has,
/// with a check on the one chosen. The default row names the microphone used in its place when
/// the default is not one.
fn mic_choices(simulated: bool, above: bool, cx: &mut Context<Shell>) -> gpui::Stateful<Div> {
    // A simulated window never names the person's devices.
    let mics = if simulated { vec![("demo".to_string(), "MacBook Pro Microphone".to_string())] } else { mics() };
    let chosen = chosen_mic().filter(|id| !simulated && mics.iter().any(|m| m.0 == *id));
    let instead = (!simulated).then(|| native::in_place_of_default(&mics)).flatten().and_then(|id| mics.iter().find(|m| m.0 == id).map(|m| m.1.clone()));
    let choices = std::iter::once((None, "The Mac’s default input".to_string(), instead)).chain(mics.iter().map(|(id, name)| (Some(id.clone()), name.clone(), None)));
    let card = menu_card("menu-mic", theme::MENU_LIST, cx).left_0();
    // Above the icon in a message box, with its name; under the control in Settings, which names it.
    let mut card = if above { card.bottom(gpui::relative(1.)).above_gap(4.).child(menu_head("Dictation microphone")) } else { card.top(gpui::relative(1.)).below_gap(4.) };
    for (n, (id, name, note)) in choices.enumerate() {
        let on = chosen == id;
        card = card.child(menu_row(("mic-choice", n), None, name, note, on).on_click(cx.listener(move |this, _, _, cx| {
            if !simulated && choose_mic(id.clone()).is_err() {
                this.warn("Could not save the microphone choice.", cx);
            }
            this.run_menu = None;
            cx.notify();
        })));
    }
    card
}

/// The microphone choice as one control for Settings: the chosen microphone, and the list under it.
pub fn mic_select(shell: &Shell, cx: &mut Context<Shell>) -> Div {
    const MENU: &str = "mic-select";
    let simulated = shell.voice_fake.is_some();
    let mics = mics();
    let chosen = chosen_mic().and_then(|id| mics.iter().find(|m| m.0 == id).map(|m| m.1.clone()));
    let open = shell.run_menu == Some(MENU);
    div()
        .relative()
        .flex_none()
        .child(
            ButtonSize::REGULAR
                .chevron()
                .button(MENU, chosen.unwrap_or_else(|| "The Mac’s default input".to_string()), false)
                .when(open, |d| d.bg(theme::wash_control_hover()))
                .on_click(cx.listener(|this, _, _, cx| {
                    this.run_menu = if this.run_menu == Some(MENU) { None } else { Some(MENU) };
                    cx.notify();
                })),
        )
        .when(open, |d| d.child(gpui::deferred(mic_choices(simulated, true, cx)).with_priority(11)))
}

/// The Mac's recognizer: AVAudioEngine's input into an on-device SFSpeechRecognizer.
mod native {
    use super::*;
    use block2::RcBlock;
    use objc2::rc::{Retained, autoreleasepool};
    use objc2::runtime::{AnyClass, AnyObject, Bool};
    use objc2::msg_send;
    use objc2_foundation::NSString;
    use std::ffi::CStr;
    use std::ptr::NonNull;

    const LISTENING: u8 = 0;
    const STOPPING: u8 = 1;
    const OVER: u8 = 2;

    fn framework(path: &CStr, class: &CStr) -> Option<&'static AnyClass> {
        // SAFETY: a system framework by its absolute path, kept loaded for the process's life.
        if unsafe { libc::dlopen(path.as_ptr(), libc::RTLD_NOW | libc::RTLD_GLOBAL) }.is_null() {
            return None;
        }
        AnyClass::get(class)
    }

    fn info(key: &str) -> bool {
        // SAFETY: NSBundle.mainBundle and a string key.
        unsafe {
            let Some(bundle_class) = AnyClass::get(c"NSBundle") else { return false };
            let bundle: Option<Retained<AnyObject>> = msg_send![bundle_class, mainBundle];
            let Some(bundle) = bundle else { return false };
            let value: Option<Retained<AnyObject>> = msg_send![&*bundle, objectForInfoDictionaryKey: &*NSString::from_str(key)];
            value.is_some()
        }
    }

    /// Whether this build can ask at all: macOS ends a program that asks for the microphone
    /// without saying why in its bundle, so only the packaged app offers dictation.
    pub fn possible() -> bool {
        static POSSIBLE: std::sync::OnceLock<bool> = std::sync::OnceLock::new();
        *POSSIBLE.get_or_init(|| cfg!(target_os = "macos") && info("NSMicrophoneUsageDescription") && info("NSSpeechRecognitionUsageDescription"))
    }

    /// Loads what the first dictation would otherwise wait for: the list of inputs and the
    /// recognizer. Neither asks for a permission or turns the microphone on.
    pub fn warm() {
        if !possible() {
            return;
        }
        let _ = std::thread::Builder::new().name("voice-warm".into()).spawn(|| {
            let _ = super::mics();
            let Some(speech) = framework(c"/System/Library/Frameworks/Speech.framework/Speech", c"SFSpeechRecognizer") else { return };
            // SAFETY: +alloc, -init and -isAvailable of SFSpeechRecognizer, per Apple's headers.
            autoreleasepool(|_| unsafe {
                let allocated: objc2::rc::Allocated<AnyObject> = msg_send![speech, alloc];
                let recognizer: Option<Retained<AnyObject>> = msg_send![allocated, init];
                if let Some(recognizer) = recognizer {
                    let _: bool = msg_send![&*recognizer, isAvailable];
                }
            });
        });
    }

    /// A short quiet sound: the dictation key turned the microphone on.
    pub fn chime() {
        let Some(sound) = AnyClass::get(c"NSSound") else { return };
        // SAFETY: +[NSSound soundNamed:], -setVolume: and -play as AppKit declares them, on the
        // main thread. A Mac without the sound returns nil and nothing plays.
        unsafe {
            let named: Option<Retained<AnyObject>> = msg_send![sound, soundNamed: &*NSString::from_str("Tink")];
            if let Some(named) = named {
                let _: () = msg_send![&*named, setVolume: 0.18f32];
                let _: bool = msg_send![&*named, play];
            }
        }
    }

    /// The Mac's audio inputs as (id, name). Listing them asks for no permission.
    pub fn mics() -> Vec<(String, String)> {
        let Some(capture) = framework(c"/System/Library/Frameworks/AVFoundation.framework/AVFoundation", c"AVCaptureDevice") else {
            return Vec::new();
        };
        // SAFETY: `devicesWithMediaType:` returns an NSArray of AVCaptureDevice, whose
        // `uniqueID` and `localizedName` are NSStrings, per Apple's headers.
        unsafe {
            autoreleasepool(|_| {
                let audio = NSString::from_str("soun");
                let devices: Option<Retained<AnyObject>> = msg_send![capture, devicesWithMediaType: &*audio];
                let Some(devices) = devices else { return Vec::new() };
                let count: usize = msg_send![&*devices, count];
                (0..count)
                    .filter_map(|i| {
                        let device: Option<Retained<AnyObject>> = msg_send![&*devices, objectAtIndex: i];
                        let device = device?;
                        let id: Option<Retained<NSString>> = msg_send![&*device, uniqueID];
                        let name: Option<Retained<NSString>> = msg_send![&*device, localizedName];
                        Some((id?.to_string(), name?.to_string()))
                    })
                    .collect()
            })
        }
    }

    #[repr(C)]
    struct PropertyAddress {
        selector: u32,
        scope: u32,
        element: u32,
    }

    #[link(name = "CoreAudio", kind = "framework")]
    unsafe extern "C" {
        fn AudioObjectGetPropertyData(
            object: u32,
            address: *const PropertyAddress,
            qualifier_size: u32,
            qualifier: *const std::ffi::c_void,
            size: *mut u32,
            data: *mut std::ffi::c_void,
        ) -> i32;
    }

    #[link(name = "AudioToolbox", kind = "framework")]
    unsafe extern "C" {
        fn AudioUnitSetProperty(unit: *mut std::ffi::c_void, property: u32, scope: u32, element: u32, data: *const std::ffi::c_void, size: u32) -> i32;
    }

    #[link(name = "IOKit", kind = "framework")]
    unsafe extern "C" {
        fn IOServiceMatching(name: *const std::ffi::c_char) -> *mut std::ffi::c_void;
        fn IOServiceGetMatchingService(port: u32, matching: *mut std::ffi::c_void) -> u32;
        fn IORegistryEntryCreateCFProperty(entry: u32, key: *const std::ffi::c_void, allocator: *const std::ffi::c_void, options: u32) -> *const std::ffi::c_void;
        fn IOObjectRelease(object: u32) -> i32;
    }

    #[link(name = "CoreFoundation", kind = "framework")]
    unsafe extern "C" {
        fn CFBooleanGetValue(boolean: *const std::ffi::c_void) -> u8;
        fn CFGetTypeID(value: *const std::ffi::c_void) -> usize;
        fn CFBooleanGetTypeID() -> usize;
        fn CFRelease(value: *const std::ffi::c_void);
    }

    /// Whether this Mac is a laptop with its lid closed. Its built-in microphone is off then.
    pub fn lid_closed() -> bool {
        // SAFETY: IOServiceGetMatchingService consumes the matching dictionary and gives an
        // object to release; IORegistryEntryCreateCFProperty takes a CFString (an NSString is
        // one) and gives a value to release, read only when it is a CFBoolean.
        unsafe {
            let power = IOServiceGetMatchingService(0, IOServiceMatching(c"IOPMrootDomain".as_ptr()));
            if power == 0 {
                return false;
            }
            let key = NSString::from_str("AppleClamshellState");
            let state = IORegistryEntryCreateCFProperty(power, (&raw const *key).cast(), std::ptr::null(), 0);
            IOObjectRelease(power);
            if state.is_null() {
                return false;
            }
            let closed = CFGetTypeID(state) == CFBooleanGetTypeID() && CFBooleanGetValue(state) != 0;
            CFRelease(state);
            closed
        }
    }

    /// The CoreAudio device with this id, as the capture devices name it.
    ///
    /// SAFETY: kAudioHardwarePropertyTranslateUIDToDevice takes a CFString (an NSString is one)
    /// as its qualifier and gives an AudioDeviceID.
    unsafe fn device_of(id: &str) -> Option<u32> {
        unsafe {
            let uid = NSString::from_str(id);
            let uid_ref: *const NSString = &*uid;
            // 'uidd' on the system object, global scope, main element.
            let address = PropertyAddress { selector: 0x7569_6464, scope: 0x676c_6f62, element: 0 };
            let (mut device, mut size) = (0u32, 4u32);
            let found = AudioObjectGetPropertyData(1, &address, std::mem::size_of::<*const NSString>() as u32, (&raw const uid_ref).cast(), &mut size, (&raw mut device).cast());
            (found == 0 && device != 0).then_some(device)
        }
    }

    /// One 32-bit property of a CoreAudio object, global scope.
    unsafe fn number(object: u32, selector: u32) -> Option<u32> {
        unsafe {
            let address = PropertyAddress { selector, scope: 0x676c_6f62, element: 0 };
            let (mut value, mut size) = (0u32, 4u32);
            (AudioObjectGetPropertyData(object, &address, 0, std::ptr::null(), &mut size, (&raw mut value).cast()) == 0).then_some(value)
        }
    }

    const TRANSPORT: u32 = 0x7472_616e; // 'tran', kAudioDevicePropertyTransportType
    const VIRTUAL: u32 = 0x7669_7274; // 'virt'
    const AGGREGATE: u32 = 0x6772_7570; // 'grup'
    const BUILT_IN: u32 = 0x626c_746e; // 'bltn'

    /// The microphone to listen to when the person chose none and the Mac's default input is
    /// not a microphone: a virtual cable or an aggregate carries other programs' sound, so
    /// dictation would hear nothing said. The built-in microphone first, then any real one.
    /// A laptop with its lid closed has its built-in microphone off, so it is passed over.
    /// None when the default is a real input, and it is used.
    pub fn in_place_of_default(mics: &[(String, String)]) -> Option<String> {
        // SAFETY: 'dIn ' (kAudioHardwarePropertyDefaultInputDevice) on the system object and
        // 'tran' on a device are 32-bit values, per CoreAudio's headers.
        unsafe {
            let default = number(1, 0x6449_6e20)?;
            if !matches!(number(default, TRANSPORT)?, VIRTUAL | AGGREGATE) {
                return None;
            }
            let closed = lid_closed();
            let kinds: Vec<(&String, u32)> =
                mics.iter().filter_map(|(id, _)| Some((id, number(device_of(id)?, TRANSPORT)?))).filter(|(_, kind)| !(closed && *kind == BUILT_IN)).collect();
            kinds
                .iter()
                .find(|(_, kind)| *kind == BUILT_IN)
                .or(kinds.iter().find(|(_, kind)| !matches!(*kind, VIRTUAL | AGGREGATE)))
                .map(|(id, _)| (*id).clone())
        }
    }

    /// Makes the engine's input listen to the microphone with this id. False when the Mac no
    /// longer has it or refuses: the engine then keeps the default input.
    ///
    /// SAFETY: `input` is an AVAudioInputNode. The calls follow CoreAudio's headers:
    /// kAudioHardwarePropertyTranslateUIDToDevice takes a CFString (an NSString is one) as its
    /// qualifier and gives an AudioDeviceID; kAudioOutputUnitProperty_CurrentDevice takes one.
    unsafe fn use_mic(input: &AnyObject, id: &str) -> bool {
        unsafe {
            let Some(device) = device_of(id) else { return false };
            let unit: *mut std::ffi::c_void = msg_send![input, audioUnit];
            // kAudioOutputUnitProperty_CurrentDevice, global scope.
            !unit.is_null() && AudioUnitSetProperty(unit, 2000, 0, 0, (&raw const device).cast(), 4) == 0
        }
    }

    pub fn listen(tell: Tell, mic: Option<String>) -> Result<Ear, String> {
        if !possible() {
            return Err("Dictation works in the installed app.".to_string());
        }
        let speech = framework(c"/System/Library/Frameworks/Speech.framework/Speech", c"SFSpeechRecognizer");
        let capture = framework(c"/System/Library/Frameworks/AVFoundation.framework/AVFoundation", c"AVCaptureDevice");
        let (Some(speech), Some(capture)) = (speech, capture) else {
            return Err("This Mac’s speech recognition could not be loaded.".to_string());
        };
        let (tx, rx) = channel();
        std::thread::Builder::new()
            .name("voice".into())
            .spawn(move || {
                autoreleasepool(|_| {
                    // SAFETY: see `run`.
                    if let Err(why) = unsafe { run(speech, capture, mic.as_deref(), &tell, &rx) } {
                        tell(Heard::Failed(why));
                    }
                })
            })
            .map_err(|_| "Dictation could not start.".to_string())?;
        Ok(Ear(tx))
    }

    fn cancelled(rx: &Receiver<Cmd>) -> bool {
        // Stop before anything was heard is a cancel too.
        !matches!(rx.try_recv(), Err(std::sync::mpsc::TryRecvError::Empty))
    }

    /// One session, on its own thread, from the permission questions to the last word.
    ///
    /// SAFETY: every selector and its argument and return types follow Apple's headers for
    /// SFSpeechRecognizer, SFSpeechAudioBufferRecognitionRequest, SFSpeechRecognitionTask,
    /// AVCaptureDevice, AVAudioEngine, AVAudioNode and AVAudioFormat. The objects live on this
    /// thread until it returns; the blocks hold their own references.
    unsafe fn run(speech: &'static AnyClass, capture: &'static AnyClass, wanted: Option<&str>, tell: &Tell, rx: &Receiver<Cmd>) -> Result<(), String> {
        unsafe {
            // Speech recognition: asked once, the first time.
            let mut allowed: isize = msg_send![speech, authorizationStatus];
            if allowed == 0 {
                let (answer, asked) = channel::<isize>();
                let block = RcBlock::new(move |status: isize| {
                    let _ = answer.send(status);
                });
                let _: () = msg_send![speech, requestAuthorization: &*block];
                allowed = asked.recv().unwrap_or(1);
            }
            if allowed != 3 {
                tell(Heard::Off(Access::Speech));
                return Ok(());
            }
            // The microphone, the same way.
            let audio = NSString::from_str("soun");
            let mut mic: isize = msg_send![capture, authorizationStatusForMediaType: &*audio];
            if mic == 0 {
                let (answer, asked) = channel::<bool>();
                let block = RcBlock::new(move |granted: Bool| {
                    let _ = answer.send(granted.as_bool());
                });
                let _: () = msg_send![capture, requestAccessForMediaType: &*audio, completionHandler: &*block];
                mic = if asked.recv().unwrap_or(false) { 3 } else { 2 };
            }
            if mic != 3 {
                tell(Heard::Off(Access::Microphone));
                return Ok(());
            }
            if cancelled(rx) {
                return Ok(());
            }
            let allocated: objc2::rc::Allocated<AnyObject> = msg_send![speech, alloc];
            let recognizer: Option<Retained<AnyObject>> = msg_send![allocated, init];
            let Some(recognizer) = recognizer else {
                return Err("Speech recognition does not know this Mac’s language.".to_string());
            };
            let on_device: bool = msg_send![&*recognizer, supportsOnDeviceRecognition];
            let ready: bool = msg_send![&*recognizer, isAvailable];
            if !on_device {
                return Err("This Mac cannot recognize speech in its language without sending audio away, so dictation is off.".to_string());
            }
            if !ready {
                return Err("Speech recognition is not available right now.".to_string());
            }
            let (Some(request_class), Some(engine_class)) = (AnyClass::get(c"SFSpeechAudioBufferRecognitionRequest"), AnyClass::get(c"AVAudioEngine")) else {
                return Err("This Mac’s speech recognition could not be loaded.".to_string());
            };
            // One session has the microphone at a time. A session that starts while the one
            // before it still shuts its engine down waits here: two engines on one input stop
            // each other, and the new one would hear nothing.
            static MICROPHONE: Mutex<()> = Mutex::new(());
            let mut microphone = Some(MICROPHONE.lock().unwrap_or_else(|e| e.into_inner()));
            // Let go of while it waited.
            if cancelled(rx) {
                return Ok(());
            }
            let allocated: objc2::rc::Allocated<AnyObject> = msg_send![request_class, alloc];
            let request: Retained<AnyObject> = msg_send![allocated, init];
            let _: () = msg_send![&*request, setShouldReportPartialResults: true];
            // The audio never leaves this Mac.
            let _: () = msg_send![&*request, setRequiresOnDeviceRecognition: true];
            let allocated: objc2::rc::Allocated<AnyObject> = msg_send![engine_class, alloc];
            let engine: Retained<AnyObject> = msg_send![allocated, init];
            let input: Retained<AnyObject> = msg_send![&*engine, inputNode];
            // The chosen microphone, before the input's format is read. One that is gone or
            // refused leaves the Mac's default, and the row names the one that listens.
            let known = mics();
            let instead = if wanted.is_none() { in_place_of_default(&known) } else { None };
            let wanted = wanted.or(instead.as_deref());
            let chose = wanted.filter(|id| use_mic(&input, id)).and_then(|id| known.iter().find(|m| m.0 == id)).map(|m| m.1.clone());
            let format: Retained<AnyObject> = msg_send![&*input, outputFormatForBus: 0usize];
            let rate: f64 = msg_send![&*format, sampleRate];
            let channels: u32 = msg_send![&*format, channelCount];
            if rate <= 0.0 || channels == 0 {
                return Err("No microphone was found.".to_string());
            }
            // The microphone's buffers go straight to the recognizer. Nothing is written down.
            let feed = request.clone();
            let (level_tell, level_at) = (tell.clone(), Mutex::new(Instant::now()));
            let (Some(format_class), Some(buffer_class)) = (AnyClass::get(c"AVAudioFormat"), AnyClass::get(c"AVAudioPCMBuffer")) else {
                return Err("This Mac’s speech recognition could not be loaded.".to_string());
            };
            let tap = RcBlock::new(move |buffer: NonNull<AnyObject>, _when: *mut AnyObject| {
                let buffer = buffer.as_ref();
                let data: *const *const f32 = msg_send![buffer, floatChannelData];
                let frames: u32 = msg_send![buffer, frameLength];
                let format: Option<Retained<AnyObject>> = msg_send![buffer, format];
                let (channels, rate): (u32, f64) = match &format {
                    Some(format) => (msg_send![&**format, channelCount], msg_send![&**format, sampleRate]),
                    None => (0, 0.),
                };
                if data.is_null() || frames == 0 || channels == 0 {
                    let _: () = msg_send![&*feed, appendAudioPCMBuffer: buffer];
                    return;
                }
                // The channel that carries the voice. An interface or a virtual cable has many
                // channels and the voice is on one of them; the recognizer hears one.
                let mut voice: (&[f32], f32) = (&[], -1.);
                for channel in 0..channels as usize {
                    let at = *data.add(channel);
                    if at.is_null() {
                        continue;
                    }
                    let samples = std::slice::from_raw_parts(at, frames as usize);
                    let peak = samples.iter().fold(0f32, |peak, s| peak.max(s.abs()));
                    if peak > voice.1 {
                        voice = (samples, peak);
                    }
                }
                let mono: Option<Retained<AnyObject>> = if channels == 1 || voice.0.is_empty() {
                    None
                } else {
                    // AVAudioPCMFormatFloat32 is 1.
                    let allocated: objc2::rc::Allocated<AnyObject> = msg_send![format_class, alloc];
                    let one: Option<Retained<AnyObject>> = msg_send![allocated, initWithCommonFormat: 1usize, sampleRate: rate, channels: 1u32, interleaved: false];
                    one.and_then(|one| {
                        let allocated: objc2::rc::Allocated<AnyObject> = msg_send![buffer_class, alloc];
                        let copy: Option<Retained<AnyObject>> = msg_send![allocated, initWithPCMFormat: &*one, frameCapacity: frames];
                        let copy = copy?;
                        let into: *const *mut f32 = msg_send![&*copy, floatChannelData];
                        if into.is_null() || (*into).is_null() {
                            return None;
                        }
                        std::ptr::copy_nonoverlapping(voice.0.as_ptr(), *into, frames as usize);
                        let _: () = msg_send![&*copy, setFrameLength: frames];
                        Some(copy)
                    })
                };
                match &mono {
                    Some(mono) => {
                        let _: () = msg_send![&*feed, appendAudioPCMBuffer: &**mono];
                    }
                    None => {
                        let _: () = msg_send![&*feed, appendAudioPCMBuffer: buffer];
                    }
                }
                // The loudest sample of this buffer, told at most eight times a second.
                let Ok(mut at) = level_at.try_lock() else { return };
                if at.elapsed() < Duration::from_millis(125) {
                    return;
                }
                *at = Instant::now();
                level_tell(Heard::Level(voice.1.max(0.)));
            });
            // No format is named: the tap takes the input's own, so a microphone that changed
            // since it was read above cannot make this call throw.
            let _: () = msg_send![&*input, installTapOnBus: 0usize, bufferSize: 1024u32, format: Option::<&AnyObject>::None, block: &*tap];
            let _: () = msg_send![&*engine, prepare];
            let mut error: *mut AnyObject = std::ptr::null_mut();
            let running: bool = msg_send![&*engine, startAndReturnError: &mut error];
            if !running {
                let _: () = msg_send![&*input, removeTapOnBus: 0usize];
                return Err("The microphone could not be started.".to_string());
            }
            // The microphone is on: what is said from here is kept for the recognizer, which
            // starts just below, so the person need not wait for it.
            tell(Heard::Ready);
            let stage = Arc::new(AtomicU8::new(LISTENING));
            let last = Arc::new(Mutex::new(Said::default()));
            let (heard_stage, heard_last, heard_tell) = (stage.clone(), last.clone(), tell.clone());
            let handler = RcBlock::new(move |result: *mut AnyObject, error: *mut AnyObject| {
                if heard_stage.load(Ordering::SeqCst) == OVER {
                    return;
                }
                if let Some(result) = result.as_ref() {
                    let best: Option<Retained<AnyObject>> = msg_send![result, bestTranscription];
                    let text: Option<Retained<NSString>> = match &best {
                        Some(best) => msg_send![&**best, formattedString],
                        None => None,
                    };
                    // The on-device recognizer starts its transcript over after a pause.
                    let text = heard_last.lock().unwrap_or_else(|e| e.into_inner()).hear(&text.map(|t| t.to_string()).unwrap_or_default());
                    let done: bool = msg_send![result, isFinal];
                    if done {
                        heard_stage.store(OVER, Ordering::SeqCst);
                        return heard_tell(Heard::Final(text));
                    }
                    heard_tell(Heard::Partial(text));
                }
                if !error.is_null() {
                    match heard_stage.swap(OVER, Ordering::SeqCst) {
                        // After Stop an error only says there is no more: what was heard stands.
                        STOPPING => heard_tell(Heard::Final(heard_last.lock().unwrap_or_else(|e| e.into_inner()).all())),
                        // While listening it is a failure, and nothing is inserted for the person.
                        LISTENING => heard_tell(Heard::Failed("Speech recognition stopped by itself.".to_string())),
                        _ => {}
                    }
                }
            });
            let task: Option<Retained<AnyObject>> = msg_send![&*recognizer, recognitionTaskWithRequest: &*request, resultHandler: &*handler];
            // The Mac's default input is the one the engine listens to.
            let device: Option<Retained<AnyObject>> = msg_send![capture, defaultDeviceWithMediaType: &*audio];
            let name: Option<Retained<NSString>> = match &device {
                Some(device) => msg_send![&**device, localizedName],
                None => None,
            };
            if let Some(name) = chose.or(name.map(|n| n.to_string())) {
                tell(Heard::Mic(name));
            }
            let quiet = |engine: &AnyObject, input: &AnyObject| {
                let _: () = msg_send![engine, stop];
                let _: () = msg_send![input, removeTapOnBus: 0usize];
            };
            let mut stopped: Option<Instant> = None;
            let mut restarts = 0;
            loop {
                match rx.recv_timeout(Duration::from_millis(200)) {
                    Ok(Cmd::Stop) if stopped.is_none() => {
                        stage.compare_exchange(LISTENING, STOPPING, Ordering::SeqCst, Ordering::SeqCst).ok();
                        quiet(&engine, &input);
                        drop(microphone.take());
                        let _: () = msg_send![&*request, endAudio];
                        stopped = Some(Instant::now());
                    }
                    Ok(Cmd::Stop) => {}
                    Ok(Cmd::Cancel) | Err(RecvTimeoutError::Disconnected) => {
                        stage.store(OVER, Ordering::SeqCst);
                        if let Some(task) = &task {
                            let _: () = msg_send![&**task, cancel];
                        }
                        if stopped.is_none() {
                            quiet(&engine, &input);
                        }
                        return Ok(());
                    }
                    Err(RecvTimeoutError::Timeout) => {
                        if stage.load(Ordering::SeqCst) == OVER {
                            if stopped.is_none() {
                                quiet(&engine, &input);
                                drop(microphone.take());
                                stopped = Some(Instant::now());
                            }
                            // The window cancels once it has the transcript; wait for that.
                            continue;
                        }
                        // The microphone went away, or the Mac slept.
                        let alive: bool = msg_send![&*engine, isRunning];
                        // An input that changed under it stops the engine: it is started again.
                        if stopped.is_none() && !alive && restarts < 2 {
                            restarts += 1;
                            let mut error: *mut AnyObject = std::ptr::null_mut();
                            let again: bool = msg_send![&*engine, startAndReturnError: &mut error];
                            if again {
                                continue;
                            }
                        }
                        if stopped.is_none() && !alive {
                            stage.store(OVER, Ordering::SeqCst);
                            let _: () = msg_send![&*input, removeTapOnBus: 0usize];
                            if let Some(task) = &task {
                                let _: () = msg_send![&**task, cancel];
                            }
                            return Err("The microphone stopped. Nothing was inserted.".to_string());
                        }
                    }
                }
            }
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn a_transcript_follows_a_word_after_one_space_and_starts_a_line_bare() {
        assert_eq!(spaced("", " hello there "), "hello there");
        assert_eq!(spaced("Fix the tests", "and the docs"), " and the docs");
        assert_eq!(spaced("Fix the tests ", "and the docs"), "and the docs");
        assert_eq!(spaced("line\n", "next"), "next");
        // Nothing heard adds nothing, not even a space.
        assert_eq!(spaced("word", "  "), "");
    }

    #[test]
    fn a_fake_recognizer_reports_what_it_was_asked() {
        let fake = Fake::default();
        let heard = Arc::new(Mutex::new(Vec::new()));
        let seen = heard.clone();
        let ear = fake.listen(Arc::new(move |h| seen.lock().unwrap().push(h))).unwrap();
        fake.hear(Heard::Ready);
        fake.hear(Heard::Partial("one".into()));
        ear.stop();
        assert_eq!(fake.asked(), ["stop"]);
        drop(ear);
        assert_eq!(fake.asked(), ["dropped"]);
        assert_eq!(*heard.lock().unwrap(), [Heard::Ready, Heard::Partial("one".into())]);
        *fake.refuse.lock().unwrap() = Some("no microphone".into());
        assert!(fake.listen(Arc::new(|_| {})).is_err());
    }
}

#[cfg(test)]
mod device_tests {
    /// Prints this Mac's inputs and the one dictation would take in place of a virtual
    /// default. It reads device names only and opens no microphone. Run by hand:
    /// cargo test --locked which_microphone -- --ignored --nocapture
    #[test]
    fn a_pause_keeps_what_was_said() {
        let mut said = super::Said::default();
        assert_eq!(said.hear("fix the"), "fix the");
        assert_eq!(said.hear("fix the failing test"), "fix the failing test");
        // A revision of the same utterance replaces it.
        assert_eq!(said.hear("Fix the failing tests"), "Fix the failing tests");
        // A pause: an empty report, then the recognizer starts over.
        assert_eq!(said.hear(""), "Fix the failing tests");
        assert_eq!(said.hear("then"), "Fix the failing tests then");
        assert_eq!(said.hear("then update the changelog"), "Fix the failing tests then update the changelog");
        assert_eq!(said.hear("and"), "Fix the failing tests then update the changelog and");
        assert_eq!(said.all(), "Fix the failing tests then update the changelog and");
        // After a pause another word of the same length is a new utterance; the same words going
        // on are not.
        let mut said = super::Said::default();
        said.hear("start");
        said.hear("");
        assert_eq!(said.hear("again"), "start again");
        said.hear("");
        assert_eq!(said.hear("again please"), "start again please");
    }

    #[test]
    #[ignore]
    fn which_microphone() {
        let mics = super::native::mics();
        for (id, name) in &mics {
            println!("input: {name} ({} chars of id)", id.len());
        }
        let instead = super::native::in_place_of_default(&mics);
        println!("lid closed: {}", super::native::lid_closed());
        println!("in place of the default: {:?}", instead.and_then(|id| mics.iter().find(|m| m.0 == id).map(|m| m.1.clone())));
    }
}

#[cfg(test)]
mod key_tests {
    use super::{Ask, OptionKey};

    #[test]
    fn two_taps_start_one_tap_stops_and_a_hold_talks_until_released() {
        let mut k = OptionKey::default();
        // One tap alone does nothing.
        assert_eq!(k.read(true, false, false, 0.00), Ask::Nothing);
        assert_eq!(k.read(false, false, false, 0.10), Ask::Nothing);
        // A second soon after starts.
        assert_eq!(k.read(true, false, false, 0.25), Ask::Nothing);
        assert_eq!(k.read(false, false, false, 0.35), Ask::Start);
        // While it listens one tap stops.
        assert_eq!(k.read(true, false, true, 2.00), Ask::Nothing);
        assert_eq!(k.read(false, false, true, 2.10), Ask::Stop);
        // Two taps far apart are two single taps.
        assert_eq!(k.read(true, false, false, 5.0), Ask::Nothing);
        assert_eq!(k.read(false, false, false, 5.1), Ask::Nothing);
        assert_eq!(k.read(true, false, false, 6.0), Ask::Nothing);
        assert_eq!(k.read(false, false, false, 6.1), Ask::Nothing);
        // Held alone it talks, and letting go stops.
        let mut k = OptionKey::default();
        assert_eq!(k.read(true, false, false, 10.0), Ask::Nothing);
        assert_eq!(k.read(true, false, false, 10.5), Ask::Start);
        assert_eq!(k.read(true, false, true, 11.0), Ask::Nothing);
        assert_eq!(k.read(false, false, true, 12.0), Ask::Stop);
    }

    #[test]
    fn option_with_a_key_a_click_or_another_modifier_never_dictates() {
        // Option-arrow: the key spoils the press, however long Option stays down.
        let mut k = OptionKey::default();
        assert_eq!(k.read(true, false, false, 0.0), Ask::Nothing);
        assert_eq!(k.spoil(), Ask::Nothing);
        assert_eq!(k.read(true, false, false, 1.0), Ask::Nothing);
        assert_eq!(k.read(false, false, false, 1.1), Ask::Nothing);
        // A tap after it is a first tap, not the second of a pair.
        assert_eq!(k.read(true, false, false, 1.2), Ask::Nothing);
        assert_eq!(k.read(false, false, false, 1.3), Ask::Nothing);
        // Option with Command is no tap.
        let mut k = OptionKey::default();
        assert_eq!(k.read(true, true, false, 0.0), Ask::Nothing);
        assert_eq!(k.read(false, false, false, 0.1), Ask::Nothing);
        assert_eq!(k.read(true, false, false, 0.2), Ask::Nothing);
        assert_eq!(k.read(false, false, false, 0.3), Ask::Nothing);
        // The other modifier let go first leaves the press a shortcut until Option is up.
        let mut k = OptionKey::default();
        assert_eq!(k.read(true, true, false, 0.0), Ask::Nothing);
        assert_eq!(k.read(true, false, false, 0.1), Ask::Nothing);
        assert_eq!(k.read(true, false, false, 0.6), Ask::Nothing);
        assert_eq!(k.read(false, false, false, 0.7), Ask::Nothing);
        // A key during push-to-talk ends it.
        let mut k = OptionKey::default();
        k.read(true, false, false, 0.0);
        assert_eq!(k.read(true, false, false, 0.5), Ask::Start);
        assert_eq!(k.spoil(), Ask::Stop);
        assert_eq!(k.read(false, false, false, 0.9), Ask::Nothing);
    }
}
