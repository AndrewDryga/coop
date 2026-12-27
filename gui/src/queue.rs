//! Messages the person writes while an agent works. Each conversation keeps its own line, in
//! order, and the window sends the oldest once the agent has answered, one at a time.

use std::collections::HashMap;

/// The conversation a message was written in. A message goes there, whatever the window shows.
#[derive(Clone, Debug, PartialEq, Eq, Hash)]
pub enum To {
    /// A task's conversation: project and task id.
    Task(String, String),
    /// The project's own conversation, in the drawer.
    Agent(String),
    /// A fork's conversation: project and fork name.
    Fork(String, String),
}

impl To {
    pub fn slot(&self) -> u8 {
        match self {
            To::Task(..) => 0,
            To::Agent(_) => 1,
            To::Fork(..) => 2,
        }
    }

    /// The name the drafts file keeps the line by, as it keeps a message box's draft.
    pub fn key(&self) -> String {
        match self {
            To::Task(project, id) => format!("task\t{project}\t{id}"),
            To::Agent(project) => format!("agent\t{project}"),
            To::Fork(project, fork) => format!("fork\t{project}\t{fork}"),
        }
    }

    pub fn edit_key(&self) -> String {
        format!("editing\t{}", self.key())
    }

    pub fn from_key(key: &str) -> Option<To> {
        let parts: Vec<&str> = key.split('\t').collect();
        match parts[..] {
            ["task", project, id] => Some(To::Task(project.into(), id.into())),
            ["agent", project] => Some(To::Agent(project.into())),
            ["fork", project, fork] => Some(To::Fork(project.into(), fork.into())),
            _ => None,
        }
    }
}

/// One message as it was written: its text with `[@name]` tags, the files those name, and the
/// checkout the files are named from. `id` names it while it waits, whatever its place.
#[derive(Clone, Debug, PartialEq)]
pub struct Queued {
    /// Only live composer messages share the current Auto forks opt-in.
    /// Delivery IDs can change on a retry or Send now. Drafts omit this.
    pub auto_forks: Option<std::time::Instant>,
    pub id: u64,
    pub text: String,
    pub files: Vec<(String, String)>,
    pub dir: String,
}

/// What the conversation's agent is doing, as far as the line needs to know.
#[derive(Clone, Debug, PartialEq)]
pub enum Seen {
    /// Starting or answering: the next message waits.
    Busy,
    /// It finished its answer and waits for the next message.
    Answered,
    /// It was stopped, failed or is not running: nothing more goes out on its own.
    Ended(String),
}

#[derive(Default, Debug)]
pub struct Line {
    pub items: Vec<Queued>,
    /// This message occupies the conversation's composer until saved or cancelled.
    pub editing: Option<u64>,
    /// Why nothing goes out on its own until the person says so.
    pub paused: Option<String>,
    /// The messages the person chose to send now, in queue order, while the agent's answer in
    /// progress stops. Nothing goes out on its own until they went.
    pub now: Option<Vec<u64>>,
    /// The agent was asked to stop its answer for `now`: it is asked once.
    pub interrupted: bool,
    /// Since when the line's task, fork or project has not been listed.
    missing: Option<f64>,
    recovered: bool,
}

#[derive(Default)]
pub struct Queues {
    lines: HashMap<To, Line>,
    ids: u64,
}

/// How long a line outlives its task, fork or project not being listed: one status reading can
/// miss a task while its files are written.
const GONE_AFTER: f64 = 60.0;

impl Queues {
    pub fn line(&self, to: &To) -> Option<&Line> {
        self.lines.get(to)
    }

    /// Every line, for the drafts file.
    pub fn lines(&self) -> impl Iterator<Item = (&To, &Line)> {
        self.lines.iter()
    }

    /// Adds a message at the end of its line; its `id` is given here.
    pub fn add(&mut self, to: To, mut message: Queued) -> u64 {
        self.ids += 1;
        message.id = self.ids;
        self.lines.entry(to).or_default().items.push(message);
        self.ids
    }

    /// Puts a message that got no answer back at the front of its line, held with `why` until
    /// the person sends it again. Every message of the line gets a new id in its order, as in
    /// `send_now`: an id is also a delivery receipt, which counts every lower id as sent.
    pub fn put_back(&mut self, to: To, message: Queued, why: impl Into<String>) -> u64 {
        let line = self.lines.entry(to).or_default();
        let editing = line.editing.and_then(|id| line.items.iter().position(|m| m.id == id));
        line.items.insert(0, message);
        for message in &mut line.items {
            self.ids += 1;
            message.id = self.ids;
        }
        line.editing = editing.map(|at| line.items[at + 1].id);
        line.paused = Some(why.into());
        (line.now, line.interrupted) = (None, false);
        line.items[0].id
    }

    /// IDs in the project transcript are durable dispatch receipts. Restored
    /// queue entries keep their IDs, and new entries follow the latest receipt.
    pub fn after(&mut self, id: u64) {
        self.ids = self.ids.max(id);
    }

    pub fn restore(&mut self, to: To, message: Queued) -> u64 {
        self.lines.entry(to.clone()).or_default().recovered = true;
        let id = message.id;
        if id == 0 {
            return self.add(to, message);
        }
        self.after(id);
        self.lines.entry(to).or_default().items.push(message);
        id
    }

    /// Messages wait here, paused or not: a new message goes behind them, so the order stays.
    pub fn waits(&self, to: &To) -> bool {
        self.lines.get(to).is_some_and(|l| !l.items.is_empty())
    }

    pub fn get(&self, to: &To, id: u64) -> Option<&Queued> {
        self.lines.get(to)?.items.iter().find(|m| m.id == id)
    }

    pub fn editing(&self, to: &To) -> Option<u64> {
        self.line(to)?.editing
    }

    /// Keep the ordinary draft intact when navigating away with an edit open.
    pub fn draft_key(&self, to: &To) -> String {
        if self.editing(to).is_some() { to.edit_key() } else { to.key() }
    }

    pub fn begin_edit(&mut self, to: &To, id: u64) {
        if let Some(line) = self.lines.get_mut(to).filter(|l| l.items.iter().any(|m| m.id == id)) {
            line.editing = Some(id);
        }
    }

    /// Replace both text and attachments in place. Cancelling leaves the original intact.
    pub fn finish_edit(&mut self, to: &To, replacement: Option<Queued>) {
        let Some(line) = self.lines.get_mut(to) else { return };
        let Some(id) = line.editing.take() else { return };
        if let Some(mut message) = replacement
            && let Some(item) = line.items.iter_mut().find(|m| m.id == id)
        {
            message.id = id;
            *item = message;
        }
    }

    pub fn remove(&mut self, to: &To, id: u64) {
        let Some(line) = self.lines.get_mut(to) else { return };
        line.items.retain(|m| m.id != id);
        if line.editing == Some(id) {
            line.editing = None;
        }
        if let Some(now) = line.now.as_mut() {
            now.retain(|n| *n != id);
            if now.is_empty() {
                (line.now, line.interrupted) = (None, false);
            }
        }
        if line.items.is_empty() {
            self.lines.remove(to);
        }
    }

    /// Holds the line until the person resumes it: after Stop, a failure or a send that failed.
    /// A send now in progress ends too: its messages wait at the front of the line.
    pub fn pause(&mut self, to: &To, why: impl Into<String>) {
        if let Some(line) = self.lines.get_mut(to).filter(|l| !l.items.is_empty()) {
            line.paused = Some(why.into());
            (line.now, line.interrupted) = (None, false);
        }
    }

    /// The person chose `ids` to go now, ahead of the rest. They move to the front in queue order
    /// and every message of the line gets a new id in its new order: an id is also the project
    /// conversation's delivery receipt, which counts every lower id as sent. The chosen messages'
    /// new ids, or `None` while an edit is open, a send now is under way or none of them waits.
    pub fn send_now(&mut self, to: &To, ids: &[u64]) -> Option<Vec<u64>> {
        let line = self.lines.get_mut(to).filter(|l| l.editing.is_none() && l.now.is_none())?;
        let (mut chosen, rest): (Vec<Queued>, Vec<Queued>) = line.items.drain(..).partition(|m| ids.contains(&m.id));
        if chosen.is_empty() {
            line.items = rest;
            return None;
        }
        let picked = chosen.len();
        chosen.extend(rest);
        for message in &mut chosen {
            self.ids += 1;
            message.id = self.ids;
        }
        let now: Vec<u64> = chosen[..picked].iter().map(|m| m.id).collect();
        line.items = chosen;
        line.now = Some(now.clone());
        (line.paused, line.interrupted, line.recovered) = (None, false, false);
        Some(now)
    }

    /// The messages chosen to go now, in their order.
    pub fn now(&self, to: &To) -> Vec<Queued> {
        let Some(line) = self.lines.get(to) else { return Vec::new() };
        let now = line.now.as_deref().unwrap_or_default();
        line.items.iter().filter(|m| now.contains(&m.id)).cloned().collect()
    }

    pub fn interrupted(&mut self, to: &To) {
        if let Some(line) = self.lines.get_mut(to) {
            line.interrupted = true;
        }
    }

    /// The chosen messages are on their way: the line delivers on its own again.
    pub fn end_now(&mut self, to: &To) {
        if let Some(line) = self.lines.get_mut(to) {
            (line.now, line.interrupted) = (None, false);
        }
    }

    /// The lines with messages chosen to go now.
    pub fn now_lines(&self) -> Vec<To> {
        self.lines.iter().filter(|(_, l)| l.now.is_some()).map(|(to, _)| to.clone()).collect()
    }

    pub fn resume(&mut self, to: &To) {
        if let Some(line) = self.lines.get_mut(to) {
            line.paused = None;
            line.recovered = false;
        }
    }

    /// Drops the lines whose task, fork or project has not been listed for a minute.
    pub fn sweep(&mut self, listed: impl Fn(&To) -> bool, now: f64) -> Vec<To> {
        let mut closed = Vec::new();
        for (to, line) in self.lines.iter_mut() {
            line.missing = if line.recovered || listed(to) { None } else { Some(line.missing.unwrap_or(now)) };
        }
        self.lines.retain(|to, l| {
            let keep = l.missing.is_none_or(|since| now - since < GONE_AFTER);
            if !keep && l.editing.is_some() {
                closed.push(to.clone());
            }
            keep
        });
        closed
    }

    /// The conversations with messages that may go out on their own.
    pub fn due_lines(&self) -> Vec<To> {
        self.lines.iter().filter(|(_, l)| l.paused.is_none() && !l.items.is_empty()).map(|(to, _)| to.clone()).collect()
    }

    /// The message to send now: the oldest, once the agent has answered. An agent that stopped
    /// pauses the line, so a message never starts it again by itself. The message stays in the
    /// line until `sent`.
    pub fn due(&mut self, to: &To, seen: Seen) -> Option<Queued> {
        let line = self.lines.get_mut(to).filter(|l| l.paused.is_none() && l.editing.is_none() && l.now.is_none())?;
        match seen {
            Seen::Busy => None,
            Seen::Ended(why) => {
                line.paused = Some(why);
                None
            }
            Seen::Answered => line.items.first().cloned(),
        }
    }

    /// The message went out.
    pub fn sent(&mut self, to: &To, id: u64) {
        self.remove(to, id);
    }
}

/// What separates the messages sent together in one: each stays whole and in its order.
pub const BETWEEN: &str = "\n\n---\n\n";

/// Several messages as one, for one answer: their texts in order with `BETWEEN` between them and
/// every file each names. The id is the last one's, so its receipt covers them all. `Err` says
/// why they cannot go together.
pub fn together(messages: &[Queued]) -> Result<Queued, String> {
    let Some(last) = messages.last() else { return Err("No message is waiting".into()) };
    let mut files: Vec<(String, String)> = Vec::new();
    for message in messages {
        if message.dir != last.dir {
            return Err("These messages name files from different checkouts. Send them one at a time.".into());
        }
        for (name, path) in &message.files {
            match files.iter().find(|(n, _)| n == name) {
                Some((_, kept)) if kept != path => {
                    return Err(format!("Two messages attach different files named {name}. Rename one or send them one at a time."));
                }
                Some(_) => {}
                None => files.push((name.clone(), path.clone())),
            }
        }
    }
    let text = messages.iter().map(|m| m.text.as_str()).collect::<Vec<_>>().join(BETWEEN);
    let auto_forks = last.auto_forks.filter(|_| messages.iter().all(|m| m.auto_forks == last.auto_forks));
    Ok(Queued { auto_forks, id: last.id, text, files, dir: last.dir.clone() })
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn renumbering_preserves_consent_and_combining_never_extends_it() {
        let mut q = Queues::default();
        let to = To::Agent("p".into());
        let now = Some(std::time::Instant::now());
        let direct = Queued { auto_forks: now, ..msg("start") };
        q.add(to.clone(), msg("handoff"));
        let id = q.add(to.clone(), direct.clone());
        q.send_now(&to, &[id]).unwrap();
        assert_eq!(together(&q.now(&to)).unwrap().auto_forks, now);
        q.put_back(to.clone(), direct, "retry");
        let items = &q.line(&to).unwrap().items;
        assert_eq!(together(&items[..2]).unwrap().auto_forks, now);
        assert_eq!(together(items).unwrap().auto_forks, None);
    }

    #[test]
    fn a_returned_message_goes_first_and_holds_its_line() {
        let mut q = Queues::default();
        let to = To::Fork("p".into(), "f".into());
        let one = q.add(to.clone(), msg("one"));
        let two = q.add(to.clone(), msg("two"));
        q.begin_edit(&to, two);
        let back = q.put_back(to.clone(), msg("back"), "It failed");
        let line = q.line(&to).unwrap();
        let texts: Vec<_> = line.items.iter().map(|m| m.text.as_str()).collect();
        assert_eq!(texts, ["back", "one", "two"]);
        // Every id is new and in order: an id is also a receipt that covers the lower ones.
        assert!(back > two && line.items[0].id == back && line.items[1].id > back && line.items[2].id > line.items[1].id);
        assert!(line.items[1].id != one);
        // The open edit follows its message, and nothing goes until the person says so.
        assert_eq!(q.editing(&to), Some(line.items[2].id));
        assert_eq!(line.paused.as_deref(), Some("It failed"));
        assert_eq!(q.due(&to, Seen::Answered), None);
    }

    fn msg(text: &str) -> Queued {
        Queued { auto_forks: None, id: 0, text: text.into(), files: Vec::new(), dir: String::new() }
    }

    /// Plays the window's part: sends what is due and records it, as the frame loop does.
    fn deliver(q: &mut Queues, to: &To, seen: Seen, out: &mut Vec<String>) -> bool {
        match q.due(to, seen) {
            Some(m) => {
                out.push(m.text);
                q.sent(to, m.id);
                true
            }
            None => false,
        }
    }

    fn ids(q: &Queues, to: &To) -> Vec<u64> {
        q.line(to).map(|l| l.items.iter().map(|m| m.id).collect()).unwrap_or_default()
    }

    #[test]
    fn restored_attachment_can_be_edited_in_place_and_retried_first() {
        let mut q = Queues::default();
        let to = To::Agent("project".into());
        let mut first = msg("Look at [@photo]");
        first.id = 12;
        first.dir = "/project".into();
        first.files.push(("photo".into(), "/project/photo.jpg".into()));
        let id = q.restore(to.clone(), first.clone());
        q.sweep(|_| false, 1.);
        q.sweep(|_| false, 180.);
        assert_eq!(ids(&q, &to), [id]);
        q.after(20);
        let later = q.add(to.clone(), msg("later"));
        assert!(later > 20);
        q.pause(&to, "Window closed before sending");
        q.begin_edit(&to, id);
        first.text = "Review [@photo]".into();
        q.finish_edit(&to, Some(first.clone()));
        q.resume(&to);
        assert_eq!(q.due(&to, Seen::Answered), Some(first));
        assert_eq!(ids(&q, &to), [id, later]);
    }

    #[test]
    fn sends_in_order_one_per_answer() {
        let mut q = Queues::default();
        let to = To::Task("p".into(), "t".into());
        for t in ["one", "two", "three"] {
            q.add(to.clone(), msg(t));
        }
        let mut out = Vec::new();
        // Nothing goes out while the agent answers.
        assert!(!deliver(&mut q, &to, Seen::Busy, &mut out));
        assert!(deliver(&mut q, &to, Seen::Answered, &mut out));
        // The sent message is in flight: the agent is busy with it, so the next waits.
        assert!(!deliver(&mut q, &to, Seen::Busy, &mut out));
        assert!(deliver(&mut q, &to, Seen::Answered, &mut out));
        assert!(deliver(&mut q, &to, Seen::Answered, &mut out));
        assert!(!deliver(&mut q, &to, Seen::Answered, &mut out));
        assert_eq!(out, ["one", "two", "three"]);
        assert!(q.line(&to).is_none());
    }

    #[test]
    fn a_message_stays_until_it_is_sent() {
        let mut q = Queues::default();
        let to = To::Agent("p".into());
        q.add(to.clone(), msg("one"));
        assert_eq!(q.due(&to, Seen::Answered).map(|m| m.text), Some("one".to_string()));
        // A send that failed pauses the line and keeps the message for a retry.
        q.pause(&to, "The project's folder is not here any more.");
        assert_eq!(q.due(&to, Seen::Answered), None);
        assert_eq!(q.line(&to).map(|l| l.items.len()), Some(1));
    }

    #[test]
    fn stop_or_failure_pauses_until_resumed() {
        let mut q = Queues::default();
        let to = To::Fork("p".into(), "f".into());
        q.add(to.clone(), msg("one"));
        q.add(to.clone(), msg("two"));
        q.pause(&to, "Stopped");
        // A paused line still holds the order: a new message goes behind it.
        assert!(q.waits(&to));
        assert_eq!(q.due(&to, Seen::Answered), None);
        q.resume(&to);
        // The agent ended: the line pauses and keeps both, so a message never restarts it.
        assert_eq!(q.due(&to, Seen::Ended("The agent stopped".into())), None);
        assert_eq!(q.line(&to).and_then(|l| l.paused.clone()).as_deref(), Some("The agent stopped"));
        assert_eq!(q.due(&to, Seen::Answered), None);
        assert_eq!(q.line(&to).map(|l| l.items.len()), Some(2));
        // An empty line has nothing to pause.
        let other = To::Agent("p".into());
        q.pause(&other, "Stopped");
        assert!(q.line(&other).is_none());
    }

    #[test]
    fn each_line_goes_to_its_own_conversation() {
        let mut q = Queues::default();
        let (a, b) = (To::Task("p".into(), "a".into()), To::Task("p".into(), "b".into()));
        q.add(a.clone(), msg("for a"));
        q.add(b.clone(), msg("for b"));
        // b's agent answered while a's still works: only b's message is due, and only to b.
        assert_eq!(q.due(&a, Seen::Busy), None);
        let due = q.due(&b, Seen::Answered).expect("b is due");
        assert_eq!(due.text, "for b");
        q.sent(&b, due.id);
        assert_eq!(q.due_lines(), vec![a.clone()]);
        assert_eq!(q.due(&a, Seen::Answered).map(|m| m.text), Some("for a".to_string()));
    }

    #[test]
    fn edit_and_remove_act_on_the_message_by_id() {
        let mut q = Queues::default();
        let to = To::Task("p".into(), "t".into());
        let files = vec![("a.png".into(), "/p/a.png".into()), ("b.txt".into(), "/p/b.txt".into())];
        q.add(to.clone(), Queued { auto_forks: None, id: 0, text: "see [@a.png] and [@b.txt]".into(), files, dir: "/p".into() });
        q.add(to.clone(), msg("two"));
        q.add(to.clone(), msg("three"));
        let [first, second, third] = ids(&q, &to)[..] else { panic!("three messages") };
        // While a message is open for rewriting, its line holds.
        q.begin_edit(&to, first);
        assert_eq!(q.due(&to, Seen::Answered), None);
        assert_ne!(q.draft_key(&to), to.key());
        let files = vec![("screen.png".into(), "/p/screen.png".into())];
        q.finish_edit(&to, Some(Queued { files: files.clone(), dir: "/p".into(), ..msg("see [@screen.png]") }));
        assert_eq!(q.get(&to, first).map(|m| m.files.clone()), Some(files));
        assert_eq!(q.draft_key(&to), to.key());
        // The open editor keeps its message when one before it goes, and a stale id does nothing.
        q.begin_edit(&to, third);
        q.remove(&to, second);
        q.remove(&to, second);
        assert_eq!(q.editing(&to), Some(third));
        assert_eq!(ids(&q, &to), [first, third]);
        q.finish_edit(&to, None);
        let mut out = Vec::new();
        while deliver(&mut q, &to, Seen::Answered, &mut out) {}
        assert_eq!(out, ["see [@screen.png]", "three"]);
    }

    #[test]
    fn a_line_goes_a_minute_after_its_conversation() {
        let mut q = Queues::default();
        let (kept, gone) = (To::Task("p".into(), "kept".into()), To::Fork("p".into(), "gone".into()));
        q.add(kept.clone(), msg("one"));
        q.add(gone.clone(), msg("two"));
        let listed = |to: &To| *to != To::Fork("p".into(), "gone".into());
        q.sweep(listed, 100.0);
        q.sweep(listed, 159.0);
        assert!(q.line(&gone).is_some());
        let id = ids(&q, &gone)[0];
        q.begin_edit(&gone, id);
        assert_eq!(q.sweep(listed, 160.0), vec![gone.clone()]);
        assert!(q.line(&gone).is_none() && q.line(&kept).is_some());
        // Listed again before the minute is up: the line stays.
        q.sweep(|_| false, 200.0);
        q.sweep(|_| true, 230.0);
        q.sweep(|_| false, 270.0);
        assert!(q.line(&kept).is_some());
    }

    #[test]
    fn sending_the_middle_message_now_keeps_the_others_in_order() {
        let mut q = Queues::default();
        let to = To::Agent("p".into());
        for t in ["A", "B", "C"] {
            q.add(to.clone(), msg(t));
        }
        let b = ids(&q, &to)[1];
        q.pause(&to, "You stopped the agent");
        let now = q.send_now(&to, &[b]).expect("B waits");
        // A second press while B goes does nothing, and nothing goes out on its own meanwhile.
        assert_eq!(q.send_now(&to, &[b]), None);
        assert_eq!(q.due(&to, Seen::Answered), None);
        assert_eq!(q.now(&to).iter().map(|m| m.text.as_str()).collect::<Vec<_>>(), ["B"]);
        assert!(q.line(&to).is_some_and(|l| l.paused.is_none()));
        // Ids follow the new order, so a receipt for B never counts A as sent.
        let order = ids(&q, &to);
        assert!(order.windows(2).all(|w| w[0] < w[1]) && order[0] == now[0]);
        assert!(order[0] > 3);
        q.end_now(&to);
        q.sent(&to, now[0]);
        let mut out = Vec::new();
        while deliver(&mut q, &to, Seen::Answered, &mut out) {}
        assert_eq!(out, ["A", "C"]);
    }

    #[test]
    fn send_all_now_goes_as_one_message_in_order_with_its_files() {
        let mut q = Queues::default();
        let to = To::Task("p".into(), "t".into());
        let file = |name: &str| (name.to_string(), format!("/p/{name}"));
        q.add(to.clone(), Queued { files: vec![file("a.png")], dir: "/p".into(), ..msg("see [@a.png]") });
        q.add(to.clone(), Queued { dir: "/p".into(), ..msg("and fix it") });
        q.add(to.clone(), Queued { files: vec![file("a.png"), file("b.txt")], dir: "/p".into(), ..msg("[@a.png] [@b.txt]") });
        let all = ids(&q, &to);
        let now = q.send_now(&to, &all).expect("all wait");
        let one = together(&q.now(&to)).expect("one message");
        assert_eq!(one.text, format!("see [@a.png]{BETWEEN}and fix it{BETWEEN}[@a.png] [@b.txt]"));
        assert_eq!(one.files, [file("a.png"), file("b.txt")]);
        assert_eq!(one.id, *now.last().unwrap());
        // Removing a chosen message takes it out of the send now too; the last ends it.
        for id in &now {
            q.remove(&to, *id);
        }
        assert!(q.now_lines().is_empty() && q.line(&to).is_none());
    }

    #[test]
    fn messages_that_cannot_go_together_say_why() {
        let a = Queued { files: vec![("x.png".into(), "/p/one/x.png".into())], dir: "/p".into(), ..msg("[@x.png]") };
        let b = Queued { files: vec![("x.png".into(), "/p/two/x.png".into())], dir: "/p".into(), ..msg("[@x.png]") };
        assert!(together(&[a.clone(), b]).is_err_and(|why| why.contains("x.png")));
        let elsewhere = Queued { dir: "/q".into(), ..msg("other") };
        assert!(together(&[a, elsewhere]).is_err());
        assert!(together(&[]).is_err());
    }

    #[test]
    fn an_open_edit_or_a_stop_holds_send_now() {
        let mut q = Queues::default();
        let to = To::Fork("p".into(), "f".into());
        q.add(to.clone(), msg("one"));
        q.add(to.clone(), msg("two"));
        let [one, two] = ids(&q, &to)[..] else { panic!("two messages") };
        q.begin_edit(&to, one);
        assert_eq!(q.send_now(&to, &[two]), None);
        q.finish_edit(&to, None);
        assert_eq!(q.send_now(&to, &[404]), None);
        assert_eq!(ids(&q, &to), [one, two]);
        let now = q.send_now(&to, &[two]).expect("two waits");
        q.interrupted(&to);
        // Stop during a send now pauses the line and keeps both, the chosen one first.
        q.pause(&to, "You stopped the agent");
        let line = q.line(&to).expect("kept");
        assert!(line.now.is_none() && !line.interrupted && line.paused.is_some());
        assert_eq!(ids(&q, &to)[0], now[0]);
        assert_eq!(q.line(&to).map(|l| l.items.len()), Some(2));
    }

    #[test]
    fn a_line_is_kept_by_the_key_its_draft_uses() {
        for to in [To::Task("p".into(), "t".into()), To::Agent("p".into()), To::Fork("p".into(), "f".into())] {
            assert_eq!(To::from_key(&to.key()), Some(to));
        }
        assert_eq!(To::from_key("task\tp"), None);
    }
}
