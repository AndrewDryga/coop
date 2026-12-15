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
    /// The name the drafts file keeps the line by, as it keeps a message box's draft.
    pub fn key(&self) -> String {
        match self {
            To::Task(project, id) => format!("task\t{project}\t{id}"),
            To::Agent(project) => format!("agent\t{project}"),
            To::Fork(project, fork) => format!("fork\t{project}\t{fork}"),
        }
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
    /// Why nothing goes out on its own until the person says so.
    pub paused: Option<String>,
    /// Since when the line's task, fork or project has not been listed.
    missing: Option<f64>,
}

#[derive(Default)]
pub struct Queues {
    lines: HashMap<To, Line>,
    /// The message open for rewriting, by its id. Its line holds while it is open.
    pub editing: Option<(To, u64)>,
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
    pub fn add(&mut self, to: To, mut message: Queued) {
        self.ids += 1;
        message.id = self.ids;
        self.lines.entry(to).or_default().items.push(message);
    }

    /// Messages wait here, paused or not: a new message goes behind them, so the order stays.
    pub fn waits(&self, to: &To) -> bool {
        self.lines.get(to).is_some_and(|l| !l.items.is_empty())
    }

    pub fn get(&self, to: &To, id: u64) -> Option<&Queued> {
        self.lines.get(to)?.items.iter().find(|m| m.id == id)
    }

    /// Rewrites one message where it stands. Empty text leaves it as it was.
    pub fn edit(&mut self, to: &To, id: u64, text: &str) {
        let text = text.trim();
        let item = self.lines.get_mut(to).and_then(|l| l.items.iter_mut().find(|m| m.id == id));
        if let Some(item) = item.filter(|_| !text.is_empty()) {
            item.text = text.to_string();
            item.files.retain(|(name, _)| text.contains(&format!("[@{name}]")));
        }
    }

    pub fn remove(&mut self, to: &To, id: u64) {
        let Some(line) = self.lines.get_mut(to) else { return };
        line.items.retain(|m| m.id != id);
        if self.editing.as_ref().is_some_and(|(t, e)| t == to && *e == id) {
            self.editing = None;
        }
        if line.items.is_empty() {
            self.lines.remove(to);
        }
    }

    /// Holds the line until the person resumes it: after Stop, a failure or a send that failed.
    pub fn pause(&mut self, to: &To, why: impl Into<String>) {
        if let Some(line) = self.lines.get_mut(to).filter(|l| !l.items.is_empty()) {
            line.paused = Some(why.into());
        }
    }

    pub fn resume(&mut self, to: &To) {
        if let Some(line) = self.lines.get_mut(to) {
            line.paused = None;
        }
    }

    /// Drops the lines whose task, fork or project has not been listed for a minute.
    pub fn sweep(&mut self, listed: impl Fn(&To) -> bool, now: f64) {
        for (to, line) in self.lines.iter_mut() {
            line.missing = if listed(to) { None } else { Some(line.missing.unwrap_or(now)) };
        }
        self.lines.retain(|_, l| l.missing.is_none_or(|since| now - since < GONE_AFTER));
        if self.editing.as_ref().is_some_and(|(to, _)| !self.lines.contains_key(to)) {
            self.editing = None;
        }
    }

    /// The conversations with messages that may go out on their own.
    pub fn due_lines(&self) -> Vec<To> {
        self.lines.iter().filter(|(_, l)| l.paused.is_none() && !l.items.is_empty()).map(|(to, _)| to.clone()).collect()
    }

    /// The message to send now: the oldest, once the agent has answered. An agent that stopped
    /// pauses the line, so a message never starts it again by itself. The message stays in the
    /// line until `sent`.
    pub fn due(&mut self, to: &To, seen: Seen) -> Option<Queued> {
        if self.editing.as_ref().is_some_and(|(t, _)| t == to) {
            return None;
        }
        let line = self.lines.get_mut(to).filter(|l| l.paused.is_none())?;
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

#[cfg(test)]
mod tests {
    use super::*;

    fn msg(text: &str) -> Queued {
        Queued { id: 0, text: text.into(), files: Vec::new(), dir: String::new() }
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
        q.add(to.clone(), Queued { id: 0, text: "see [@a.png] and [@b.txt]".into(), files, dir: "/p".into() });
        q.add(to.clone(), msg("two"));
        q.add(to.clone(), msg("three"));
        let [first, second, third] = ids(&q, &to)[..] else { panic!("three messages") };
        // While a message is open for rewriting, its line holds.
        q.editing = Some((to.clone(), first));
        assert_eq!(q.due(&to, Seen::Answered), None);
        q.edit(&to, first, "see [@a.png] only");
        q.editing = None;
        assert_eq!(q.get(&to, first).map(|m| m.files.clone()), Some(vec![("a.png".to_string(), "/p/a.png".to_string())]));
        // Empty text keeps the message as it was.
        q.edit(&to, first, "  ");
        assert_eq!(q.get(&to, first).map(|m| m.text.as_str()), Some("see [@a.png] only"));
        // The open editor keeps its message when one before it goes, and a stale id does nothing.
        q.editing = Some((to.clone(), third));
        q.remove(&to, second);
        q.remove(&to, second);
        assert_eq!(q.editing, Some((to.clone(), third)));
        assert_eq!(ids(&q, &to), [first, third]);
        q.editing = None;
        let mut out = Vec::new();
        while deliver(&mut q, &to, Seen::Answered, &mut out) {}
        assert_eq!(out, ["see [@a.png] only", "three"]);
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
        q.sweep(listed, 160.0);
        assert!(q.line(&gone).is_none() && q.line(&kept).is_some());
        // Listed again before the minute is up: the line stays.
        q.sweep(|_| false, 200.0);
        q.sweep(|_| true, 230.0);
        q.sweep(|_| false, 270.0);
        assert!(q.line(&kept).is_some());
    }

    #[test]
    fn a_line_is_kept_by_the_key_its_draft_uses() {
        for to in [To::Task("p".into(), "t".into()), To::Agent("p".into()), To::Fork("p".into(), "f".into())] {
            assert_eq!(To::from_key(&to.key()), Some(to));
        }
        assert_eq!(To::from_key("task\tp"), None);
    }
}
