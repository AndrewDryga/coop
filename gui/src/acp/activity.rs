//! Public tool events only. Finishing a launch or a wait does not finish the child.
use super::{Item, StepState, Thread, locked};
use serde::{Deserialize, Serialize};
use serde_json::Value;
use std::collections::BTreeMap;

#[derive(Clone, Copy, Debug, Eq, PartialEq, Serialize, Deserialize)]
pub enum Phase {
    Starting,
    Running,
    Invoking,
    Launched,
    Finished,
    Done,
    Stopped,
    Failed,
    Unknown,
    Message,
}

impl Phase {
    pub fn active(self) -> bool {
        matches!(self, Self::Starting | Self::Running | Self::Invoking)
    }
}

#[derive(Clone, Debug, Serialize, Deserialize)]
pub struct Report {
    id: String,
    #[serde(default, skip_serializing_if = "String::is_empty")]
    alias: String,
    pub label: String,
    pub phase: Phase,
}

fn short(text: &str) -> String {
    text.lines().next().unwrap_or_default().trim().chars().filter(|c| !c.is_control()).take(96).collect()
}

fn child(id: &str, name: &str, phase: Phase) -> Report {
    Report { alias: String::new(), id: short(id), label: short(name.rsplit('/').next().unwrap_or(name)), phase }
}

fn named(title: &str) -> Option<Report> {
    let (what, who) = title.split_once(" subagent ")?;
    let phase = match what {
        "Start" | "Interact with" => Phase::Running,
        "Complete" => Phase::Done,
        "Interrupt" => Phase::Stopped,
        _ => return None,
    };
    Some(child(who, who, phase))
}

impl Thread {
    pub(super) fn note_activity(&self, at: usize, update: &Value) {
        let raw = &update["rawInput"];
        let meta = &update["_meta"]["claudeCode"];
        let title = update["title"].as_str().unwrap_or_default();
        let tool = meta["toolName"].as_str().unwrap_or(title);
        let mut reports = Vec::new();
        if let Some(id) = raw["agentThreadId"].as_str() {
            let phase = match raw["activityKind"].as_str() {
                Some("started" | "interacted") => Phase::Running,
                Some("interrupted") => Phase::Stopped,
                Some("completed") => Phase::Done,
                _ => Phase::Unknown,
            };
            reports.push(child(id, raw["agentPath"].as_str().unwrap_or_default(), phase));
        } else if let Some(report) = named(title) {
            reports.push(report);
        } else if matches!(tool, "Agent" | "Task") && raw.is_object() {
            let name = raw["name"].as_str().filter(|s| !s.trim().is_empty());
            let desc = raw["description"].as_str().filter(|s| !s.trim().is_empty()).unwrap_or(title);
            let label = match name {
                Some(name) if name != desc => format!("{} · {}", short(name), short(desc)),
                _ => short(desc),
            };
            reports.push(Report {
                alias: String::new(),
                id: short(update["toolCallId"].as_str().unwrap_or(title)),
                label,
                phase: Phase::Invoking,
            });
        }
        if let Some(states) = raw["agentsStates"].as_object() {
            for (id, state) in states.iter().take(64) {
                let phase = match state["status"].as_str() {
                    Some("pendingInit") => Phase::Starting,
                    Some("running") => Phase::Running,
                    Some("completed") => Phase::Done,
                    Some("interrupted" | "shutdown") => Phase::Stopped,
                    Some("errored" | "notFound") => Phase::Failed,
                    _ => continue,
                };
                reports.push(child(id, "", phase));
            }
        }
        if matches!(tool, "SendMessage" | "sendInput" | "send_input") {
            let to = raw["to"].as_str().or_else(|| raw["recipient"].as_str()).or_else(|| raw["receiverThreadIds"][0].as_str());
            if let Some(to) = to {
                let from = raw["senderThreadId"].as_str().or_else(|| meta["parentToolUseId"].as_str()).unwrap_or_default();
                reports.push(Report { alias: String::new(), id: short(to), label: short(from), phase: Phase::Message });
            }
        }
        let response = &meta["toolResponse"];
        if reports.is_empty() && !response.is_object() {
            return;
        }
        let mut map = locked(&self.activity);
        let kept = map.entry(at).or_default();
        for report in reports {
            if let Some(old) =
                kept.iter_mut().find(|r| r.id == report.id && (r.phase == Phase::Message) == (report.phase == Phase::Message))
            {
                if !report.label.is_empty() {
                    old.label = report.label;
                }
                if report.phase != Phase::Unknown {
                    old.phase = report.phase;
                }
            } else {
                kept.push(report);
            }
        }
        if let [r] = kept.as_mut_slice()
            && r.phase != Phase::Message
        {
            if let Some(id) = response["agentId"].as_str() {
                r.alias = short(id);
            }
            match response["status"].as_str() {
                Some("async_launched") => r.phase = Phase::Launched,
                Some("completed") => r.phase = Phase::Done,
                Some("failed" | "error") => r.phase = Phase::Failed,
                Some("cancelled" | "stopped") => r.phase = Phase::Stopped,
                _ => {}
            }
        }
        if kept.is_empty() {
            map.remove(&at);
        }
    }
}

pub(super) fn restore(saved: Option<&Value>, title: &str) -> Option<Vec<Report>> {
    let mut reports: Vec<Report> =
        saved.and_then(|v| serde_json::from_value(v.clone()).ok()).or_else(|| named(title).map(|event| vec![event]))?;
    for report in &mut reports {
        if report.phase != Phase::Message
            && let Some(("general-purpose" | "fork", desc)) = report.label.split_once(" · ")
        {
            report.label = desc.into();
        }
    }
    Some(reports)
}

#[derive(Default)]
pub struct Team {
    pub children: Vec<Report>,
    pub messages: Vec<String>,
}

impl Team {
    fn add(&mut self, report: &Report, step: Option<&StepState>) {
        if report.phase == Phase::Message {
            let name = |id: &str| {
                self.children
                    .iter()
                    .find(|r| !id.is_empty() && (r.id == id || r.alias == id))
                    .map(|r| r.label.split(" · ").next().unwrap_or(&r.label))
            };
            let from = name(&report.label);
            let to = name(&report.id).unwrap_or(&report.id);
            let target = if to == report.id && to.len() >= 32 && !to.contains(' ') { "subagent" } else { to };
            let route = from.map_or_else(|| format!("Message to {target}"), |s| format!("{s} → {target}"));
            self.messages.push(match step {
                Some(StepState::Failed) => format!("{route} · Failed"),
                Some(StepState::Interrupted) => format!("{route} · Stopped"),
                Some(StepState::Running(..)) => format!("{route} · Sending"),
                None => route,
            });
            return;
        }
        let mut next = report.clone();
        if !next.label.is_empty() && (next.phase.active() || next.phase == Phase::Launched) {
            next.phase = match step {
                Some(StepState::Failed) => Phase::Failed,
                Some(StepState::Interrupted) => Phase::Stopped,
                None if next.phase == Phase::Invoking => Phase::Launched,
                _ => next.phase,
            };
        }
        if let Some(prev) = self.children.iter_mut().find(|r| r.id == next.id) {
            // A wait can repeat a stale snapshot after the child has already reported its end.
            if next.label.is_empty() {
                if !prev.phase.active() && next.phase.active() {
                    return;
                }
            } else {
                prev.label = next.label;
            }
            if next.phase != Phase::Unknown {
                prev.phase = next.phase;
            }
        } else {
            if next.label.is_empty() {
                next.label = format!("Subagent {}", self.children.len() + 1);
            }
            self.children.push(next);
        }
    }
}

impl Thread {
    /// With child sessions disabled, Claude drains background agents before a
    /// normal end_turn. This confirms their lifetime, not a successful result.
    pub(super) fn finish_launches(&self, completed: bool) {
        let from = self.settled.load(super::Ordering::Relaxed);
        let mut reports = locked(&self.activity);
        let steps = locked(&self.steps);
        for (i, entries) in reports.range_mut(from..) {
            for r in entries {
                if matches!(r.phase, Phase::Launched | Phase::Invoking) {
                    r.phase = match steps.get(i) {
                        Some(StepState::Interrupted) => Phase::Stopped,
                        Some(StepState::Failed) => Phase::Failed,
                        None if completed && r.phase == Phase::Launched => Phase::Finished,
                        _ => Phase::Unknown,
                    };
                }
            }
        }
    }

    /// One summary per turn, attached to its last relevant step even when text interleaves.
    pub fn teams(&self, items: &[Item], working: bool) -> BTreeMap<usize, Team> {
        let reports = locked(&self.activity);
        let mut teams = BTreeMap::new();
        if reports.is_empty() {
            return teams;
        }
        let steps = locked(&self.steps);
        let boundary = self.settled.load(super::Ordering::Relaxed);
        let mut latest = None;
        let mut team = Team::default();
        for (i, item) in items.iter().enumerate() {
            if i == boundary || matches!(item, Item::You(_)) {
                if let Some(at) = latest.take() {
                    teams.insert(at, std::mem::take(&mut team));
                }
            }
            if matches!(item, Item::Tool(_))
                && let Some(list) = reports.get(&i)
            {
                for report in list {
                    team.add(report, steps.get(&i));
                }
                latest = Some(i);
            }
        }
        if let Some(at) = latest {
            teams.insert(at, team);
        }
        for (at, team) in &mut teams {
            if !working || *at < boundary || Some(*at) != latest {
                for r in &mut team.children {
                    if r.phase.active() || r.phase == Phase::Launched {
                        r.phase = Phase::Unknown;
                    }
                }
            }
        }
        teams
    }

    pub fn working_label(&self, items: &[Item], live: Option<(usize, f64, bool)>) -> String {
        if let Some((at, _, command)) = live
            && let Some(Item::Tool(title)) = items.get(at)
        {
            if command {
                return "Running a command".into();
            }
            return match title.as_str() {
                "wait" | "waitAgent" | "wait_agent" if !locked(&self.activity).is_empty() => "Waiting for subagents".into(),
                "sendInput" | "SendMessage" => "Sending a message".into(),
                "spawnAgent" | "spawn_agent" => "Starting a subagent".into(),
                "" | "a tool" => "Running a tool".into(),
                _ => short(title),
            };
        }
        if matches!(items.last(), Some(Item::Agent(_))) { "Writing".into() } else { "Waiting for a response".into() }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::acp::{Spec, State};
    use serde_json::json;

    #[test]
    fn launch_wait_and_completion_are_distinct_and_survive_reload() {
        let file = std::env::temp_dir().join(format!("coop-gui-activity-{}.json", std::process::id()));
        let spec = Spec { file: file.to_string_lossy().into_owned(), ..Default::default() };
        let t = Thread::open(spec.clone());
        t.push(Item::You("start".into()));
        for (at, (id, kind)) in [("a", "started"), ("b", "started"), ("a", "completed")].into_iter().enumerate() {
            let event = json!({"rawInput":{"agentThreadId":id,"agentPath":format!("/root/{id}"),"activityKind":kind},"status":"completed"});
            t.note_detail(at + 1, &event);
            t.note_status(at + 1, &event);
            t.push(Item::Tool("agent".into()));
        }
        t.note_detail(4, &json!({"title":"sendInput","rawInput":{"senderThreadId":"b","receiverThreadIds":["a"]}}));
        t.push(Item::Tool("sendInput".into()));
        t.push(Item::Tool("wait".into()));
        t.note_detail(5, &json!({"rawInput":{"agentsStates":{"a":{"status":"running"},"b":{"status":"running"}}},"status":"completed"}));
        t.note_status(5, &json!({"status":"failed"}));
        let active = t.teams(&t.items(), true);
        let team = &active[&5];
        assert_eq!(team.children.len(), 2);
        assert_eq!(team.children[0].phase, Phase::Done);
        assert_eq!(team.children[1].phase, Phase::Running);
        assert_eq!(team.messages, ["b → a"]);
        t.keep();
        let restored = Thread::open(spec);
        assert_eq!(restored.teams(&restored.items(), false)[&5].children[1].phase, Phase::Unknown);
        t.settled.store(t.items().len(), super::super::Ordering::Relaxed);
        t.push(Item::Coop("next".into()));
        assert_eq!(t.teams(&t.items(), true)[&5].children[1].phase, Phase::Unknown);
        let _ = std::fs::remove_file(file);
    }

    #[test]
    fn background_agents_settle_only_at_a_clean_end_and_keep_distinct_routes() {
        for completed in [true, false] {
            let t = Thread::shown(vec![], State::Working);
            for (i, name) in ["Count files", "Check names", "Failed"].iter().enumerate() {
                t.push(Item::Tool(name.to_string()));
                t.note_detail(
                    i,
                    &json!({"toolCallId":name,"_meta":{"claudeCode":{"toolName":"Agent"}},
                    "rawInput":{"subagent_type":"general-purpose","description":name}}),
                );
                t.note_detail(
                    i,
                    &json!({"_meta":{"claudeCode":{"toolResponse":{"agentId":format!("agent-{i}"),"status":"async_launched"}}}}),
                );
                t.note_status(i, &json!({"status":if i==2 {"failed"} else {"completed"}}));
            }
            t.push(Item::Tool("SendMessage".into()));
            t.note_detail(
                3,
                &json!({"title":"SendMessage","rawInput":{"to":"agent-0"},"_meta":{"claudeCode":{"parentToolUseId":"Check names"}}}),
            );
            t.finish_launches(completed);
            let teams = t.teams(&t.items(), false);
            let team = &teams[&3];
            assert_eq!(team.messages, ["Check names → Count files"]);
            assert_eq!(team.children[0].phase, if completed { Phase::Finished } else { Phase::Unknown });
            assert_eq!(team.children[2].phase, Phase::Failed);
        }
    }

    #[test]
    fn background_launch_and_titleless_result_are_distinct() {
        let t = Thread::shown(vec![Item::Tool("Explore".into())], State::Working);
        t.note_detail(0, &json!({"_meta":{"claudeCode":{"toolName":"Agent"}},"rawInput":{"name":"A","description":"Compare sources"}}));
        t.settled.store(0, super::super::Ordering::Relaxed);
        let phase = || t.teams(&t.items(), true)[&0].children[0].phase;
        assert_eq!(phase(), Phase::Invoking);
        t.note_status(0, &json!({"status":"completed"}));
        assert_eq!(phase(), Phase::Launched);
        t.note_detail(0, &json!({"_meta":{"claudeCode":{"toolResponse":{"status":"completed","agentId":"agent-a"}}}}));
        assert_eq!(phase(), Phase::Done);
        t.push(Item::Tool("SendMessage".into()));
        t.note_detail(1, &json!({"title":"SendMessage","rawInput":{"to":"agent-a"}}));
        assert_eq!(t.teams(&t.items(), true)[&1].messages, ["Message to A"]);
        t.push(Item::Tool("other".into()));
        t.note_detail(2, &json!({"title":"Start subagent test"}));
        t.note_status(2, &json!({"status":"failed"}));
        assert_eq!(t.teams(&t.items(), true)[&2].children[1].phase, Phase::Failed);
        t.note_status(2, &json!({"status":"cancelled"}));
        assert_eq!(t.teams(&t.items(), true)[&2].children[1].phase, Phase::Stopped);
        assert_eq!(t.working_label(&t.items(), None), "Waiting for a response");
    }
}
