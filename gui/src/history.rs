//! What each loop did, stage by stage, for the timeline.
//!
//! coop keeps one line per stage of every loop run in `<project>/.agent/runs/<run>.jsonl`: the
//! stage (work, a review, the checks between tasks), when it started and ended, how it ended,
//! which agent ran it, what it cost, and for a work stage the tasks it finished. A fork keeps
//! the same files in its own folder. Nothing else records when a task was worked on, so a
//! task's history is read from these.
//!
//! A stage names the tasks it finished and not the task it was on. The loop works one task at a
//! time, so the work stages since the last finished one belong to the tasks the next one
//! finishes; the review that follows a task belongs to it; and a final review belongs to every
//! task its run finished.

use std::collections::HashMap;
use std::path::{Path, PathBuf};
use std::sync::{LazyLock, Mutex};
use std::time::SystemTime;

use serde_json::Value;

use crate::model::{TaskState, World, day_frac, parse_time};

/// What a stage was, for its colour.
#[derive(Clone, Copy, PartialEq, Debug)]
pub enum Phase {
    /// An agent doing the task.
    Work,
    /// A review of finished work: between tasks, or the run's final one.
    Review,
    /// Getting ready: the first check of a run, a rebase.
    Other,
}

/// One stage of a run, placed in time. Times are days, as the timeline counts them.
#[derive(Clone, Debug)]
pub struct Seg {
    pub phase: Phase,
    /// coop's name for the stage: work, between, signoff, verify, candidate-review.
    pub stage: String,
    pub begin: f64,
    pub end: f64,
    /// It ended well. A work stage that did not is a failed attempt.
    pub ok: bool,
    /// The agent that ran it, as `claude:fable`.
    pub agent: String,
    pub cost: f32,
    pub tokens: u64,
    /// A review that sent work back.
    pub sent_back: bool,
    /// The task it belongs to, when that can be told.
    pub task: Option<String>,
}

impl Seg {
    pub fn minutes(&self) -> f64 {
        (self.end - self.begin).max(0.0) * 24.0 * 60.0
    }

    /// What the stage was, in words a person uses.
    pub fn name(&self) -> &'static str {
        match (self.phase, self.stage.as_str()) {
            (Phase::Work, _) if !self.ok => "Failed attempt",
            (Phase::Work, _) => "Work",
            (Phase::Review, "between") => "Review",
            (Phase::Review, _) if self.sent_back => "Final review, sent back",
            (Phase::Review, _) => "Final review",
            (_, "rebase") => "Rebase",
            _ => "Getting ready",
        }
    }
}

/// One runner's stages in order: the project's loop, or one fork's.
#[derive(Clone, Default)]
pub struct Lane {
    /// "Loop", or a fork's name.
    pub name: String,
    pub fork: bool,
    pub segs: Vec<Seg>,
    /// Work at the end of its newest run that finished no task yet: what is being worked on now.
    pub open: Vec<Seg>,
}

/// A project's recorded history.
#[derive(Clone, Default)]
pub struct History {
    pub by_task: HashMap<String, Vec<Seg>>,
    pub lanes: Vec<Lane>,
}

impl History {
    /// How long a finished task took an agent, work and reviews together, in days: the middle
    /// value of the tasks that have a record. `None` with fewer than three.
    pub fn typical_days(&self) -> Option<f64> {
        let mut took: Vec<f64> = self.by_task.values().map(|segs| segs.iter().map(|s| (s.end - s.begin).max(0.0)).sum::<f64>()).filter(|d| *d > 0.0).collect();
        if took.len() < 3 {
            return None;
        }
        crate::model::median(&mut took)
    }
}

/// The stages of one run file, with the task each belongs to where the run says.
pub fn parse_run(text: &str) -> (Vec<Seg>, Vec<Seg>) {
    let mut segs: Vec<Seg> = Vec::new();
    // Work that no stage has claimed yet, the tasks the last work stage finished, and every task
    // this run finished.
    let (mut pending, mut last, mut all): (Vec<usize>, Vec<String>, Vec<String>) = (Vec::new(), Vec::new(), Vec::new());
    for line in text.lines() {
        let Ok(v) = serde_json::from_str::<Value>(line) else { continue };
        let text_of = |key: &str| v.get(key).and_then(Value::as_str).unwrap_or("").to_string();
        let (Some(begin), Some(end)) = (parse_time(&text_of("start")).map(day_frac), parse_time(&text_of("end")).map(day_frac)) else { continue };
        let stage = text_of("stage");
        let phase = match stage.as_str() {
            "work" => Phase::Work,
            "between" | "signoff" | "verify" | "candidate-review" => Phase::Review,
            _ => Phase::Other,
        };
        let outcome = text_of("outcome");
        let (provider, model) = (text_of("provider"), text_of("model"));
        let finished: Vec<String> = v.get("finished").and_then(Value::as_array).map(|a| a.iter().filter_map(|id| id.as_str().map(String::from)).collect()).unwrap_or_default();
        segs.push(Seg {
            phase,
            stage: stage.clone(),
            begin,
            end: end.max(begin),
            ok: outcome == "success" || outcome.is_empty(),
            agent: if model.is_empty() { provider } else { format!("{provider}:{model}") },
            cost: v.get("cost_usd").and_then(Value::as_f64).unwrap_or(0.0) as f32,
            tokens: v.get("in_tok").and_then(Value::as_u64).unwrap_or(0) + v.get("out_tok").and_then(Value::as_u64).unwrap_or(0),
            sent_back: v.get("reopened").and_then(Value::as_u64).unwrap_or(0) > 0,
            task: None,
        });
        let at = segs.len() - 1;
        match phase {
            Phase::Work if !finished.is_empty() => {
                pending.push(at);
                for i in pending.drain(..) {
                    segs[i].task = finished.first().cloned();
                }
                all.extend(finished.iter().cloned());
                last = finished;
            }
            Phase::Work => pending.push(at),
            // The review between tasks is of the task just finished.
            Phase::Review if stage == "between" => segs[at].task = last.first().cloned(),
            // A final review is of every task the run finished before it. One that a run starts
            // with was left over from an earlier run, whose tasks this file does not name.
            Phase::Review => segs[at].task = (!all.is_empty()).then(|| all.join("\t")),
            _ => {}
        }
    }
    let open: Vec<Seg> = pending.iter().map(|i| segs[*i].clone()).collect();
    (segs, open)
}

/// A run file's stages as last parsed, with the file's time and size then.
struct Parsed {
    modified: SystemTime,
    len: u64,
    segs: Vec<Seg>,
    open: Vec<Seg>,
}

/// The parsed run files of each `.agent/runs` folder. The timeline reads every project's history
/// again every twenty seconds, and most run files have not changed since: only a new file, or one
/// whose time or size moved (a run still writing stages), is read and parsed again.
static PARSED: LazyLock<Mutex<HashMap<PathBuf, HashMap<PathBuf, Parsed>>>> = LazyLock::new(Default::default);

/// Reads one runner's run files, newest last. Only the files that changed in the last `days`.
fn read_lane(name: &str, fork: bool, dir: &str, days: u64) -> Lane {
    let runs = Path::new(dir).join(".agent/runs");
    let mut parsed = PARSED.lock().unwrap_or_else(|e| e.into_inner()).remove(&runs).unwrap_or_default();
    let lane = read_runs(name, fork, &runs, days, &mut parsed);
    PARSED.lock().unwrap_or_else(|e| e.into_inner()).insert(runs, parsed);
    lane
}

/// Reads the run files in `runs`, taking each unchanged one from `parsed`, and leaves in `parsed`
/// only the files read this time.
fn read_runs(name: &str, fork: bool, runs: &Path, days: u64, parsed: &mut HashMap<PathBuf, Parsed>) -> Lane {
    let mut files: Vec<(SystemTime, PathBuf, u64)> = std::fs::read_dir(runs)
        .into_iter()
        .flatten()
        .flatten()
        .filter(|e| e.file_name().to_string_lossy().ends_with(".jsonl") && !e.file_name().to_string_lossy().ends_with(".peers.jsonl"))
        .filter_map(|e| {
            let meta = e.metadata().ok()?;
            Some((meta.modified().ok()?, e.path(), meta.len()))
        })
        .filter(|(at, _, _)| at.elapsed().is_ok_and(|age| age.as_secs() < days * 86_400))
        .collect();
    files.sort();
    // A project can hold years of runs. The newest are the ones a chart of months can show.
    let skip = files.len().saturating_sub(400);
    let mut lane = Lane { name: name.to_string(), fork, ..Default::default() };
    let mut kept = HashMap::new();
    for (modified, path, len) in files.into_iter().skip(skip) {
        let file = match parsed.remove(&path) {
            Some(p) if p.modified == modified && p.len == len => p,
            _ => {
                let Ok(text) = std::fs::read_to_string(&path) else { continue };
                let (segs, open) = parse_run(&text);
                Parsed { modified, len, segs, open }
            }
        };
        lane.segs.extend(file.segs.iter().cloned());
        lane.open = file.open.clone();
        kept.insert(path, file);
    }
    *parsed = kept;
    lane.segs.sort_by(|a, b| a.begin.total_cmp(&b.begin));
    lane
}

/// Puts lanes together into a project's history: each stage under the task it belongs to.
pub fn assemble(lanes: Vec<Lane>) -> History {
    let mut by_task: HashMap<String, Vec<Seg>> = HashMap::new();
    for seg in lanes.iter().flat_map(|l| l.segs.iter()) {
        for id in seg.task.iter().flat_map(|ids| ids.split('\t')) {
            by_task.entry(id.to_string()).or_default().push(Seg { task: Some(id.to_string()), stage: seg.stage.clone(), agent: seg.agent.clone(), ..*seg });
        }
    }
    for segs in by_task.values_mut() {
        segs.sort_by(|a, b| a.begin.total_cmp(&b.begin));
    }
    History { by_task, lanes }
}

pub type ProjectFolders = (String, String, Vec<(String, String)>);

/// Each project's history, by (name, folder, its forks' (name, folder)). The parsed run files of
/// any other folder, such as a fork that is gone, are dropped.
pub fn read_all(places: Vec<ProjectFolders>) -> Vec<(String, History)> {
    let read: Vec<(String, History)> = places.iter().map(|(name, dir, forks)| (name.clone(), self::read(dir, forks))).collect();
    let runs = |dir: &String| Path::new(dir).join(".agent/runs");
    let kept: std::collections::HashSet<PathBuf> =
        places.iter().flat_map(|(_, dir, forks)| std::iter::once(runs(dir)).chain(forks.iter().map(|f| runs(&f.1)))).collect();
    PARSED.lock().unwrap_or_else(|e| e.into_inner()).retain(|folder, _| kept.contains(folder));
    read
}

/// A project's history from its folder and its forks' folders, by (name, folder).
pub fn read(dir: &str, forks: &[(String, String)]) -> History {
    let mut lanes = vec![read_lane("Loop", false, dir, 200)];
    lanes.extend(forks.iter().map(|(name, at)| read_lane(name, true, at, 200)));
    lanes.retain(|l| !l.segs.is_empty());
    assemble(lanes)
}

/// A history for simulated data, made from the simulated tasks so the chart has stages to show:
/// each finished task was worked, reviewed and closed by its commit; one was sent back once; a
/// task in progress is being worked now.
pub fn simulated(w: &World) -> HashMap<String, History> {
    let now = day_frac(std::time::SystemTime::now());
    let mut out = HashMap::new();
    for p in &w.projects {
        let mut loop_lane = Lane { name: "Loop".into(), ..Default::default() };
        let mut fork_lanes: HashMap<String, Lane> = HashMap::new();
        for (n, t) in p.tasks.iter().enumerate() {
            // A steady number from the task's id, so the picture is the same every time.
            let seed = t.id.bytes().fold(7u32, |h, b| h.wrapping_mul(31).wrapping_add(b as u32));
            let part = |k: u32| ((seed >> (k * 5)) % 100) as f64 / 100.0;
            let agent = if n % 3 == 0 { "codex:gpt-6.2-astra" } else { "claude:fable" };
            let lane = match &t.fork {
                Some(name) => fork_lanes.entry(name.clone()).or_insert_with(|| Lane { name: name.clone(), fork: true, ..Default::default() }),
                None => &mut loop_lane,
            };
            let seg = |phase: Phase, stage: &str, begin: f64, end: f64, ok: bool, sent_back: bool| Seg {
                phase,
                stage: stage.into(),
                begin,
                end,
                ok,
                agent: agent.into(),
                cost: ((end - begin) * 24.0 * 3.1) as f32,
                tokens: ((end - begin) * 24.0 * 900_000.0) as u64,
                sent_back,
                task: Some(t.id.clone()),
            };
            match t.state {
                TaskState::Done => {
                    let Some(closed) = w.shipped.iter().find(|c| c.project == p.name && c.task == t.id).map(|c| day_frac(c.at)) else { continue };
                    let (work, review) = ((14.0 + 46.0 * part(0)) / 1440.0, (4.0 + 9.0 * part(1)) / 1440.0);
                    let mut at = closed - work - review - 2.0 / 1440.0;
                    // One in five failed an attempt first; one in six was sent back by its review.
                    if seed % 5 == 0 {
                        lane.segs.push(seg(Phase::Work, "work", at - 9.0 / 1440.0, at - 3.0 / 1440.0, false, false));
                    }
                    if seed % 6 == 0 {
                        let first = work * 0.6;
                        lane.segs.push(seg(Phase::Work, "work", at - first - review - 4.0 / 1440.0, at - review - 4.0 / 1440.0, true, false));
                        lane.segs.push(seg(Phase::Review, "signoff", at - review - 3.0 / 1440.0, at - 3.0 / 1440.0, true, true));
                    }
                    lane.segs.push(seg(Phase::Work, "work", at, at + work, true, false));
                    at += work + 1.0 / 1440.0;
                    lane.segs.push(seg(Phase::Review, "between", at, at + review, true, false));
                }
                TaskState::InProgress if t.worker.is_some() || t.fork.is_some() => {
                    let begun = now - (10.0 + 50.0 * part(2)) / 1440.0;
                    // The attempt before the one it is on now, which failed. The one under way has
                    // no record yet: a stage is written when it ends.
                    if seed % 2 == 0 {
                        lane.open.push(seg(Phase::Work, "work", begun - 16.0 / 1440.0, begun - 4.0 / 1440.0, false, false));
                    }
                    let _ = begun;
                }
                _ => {}
            }
        }
        let mut lanes = vec![loop_lane];
        let mut forks: Vec<Lane> = fork_lanes.into_values().collect();
        forks.sort_by(|a, b| a.name.cmp(&b.name));
        lanes.extend(forks);
        for lane in &mut lanes {
            lane.segs.sort_by(|a, b| a.begin.total_cmp(&b.begin));
        }
        lanes.retain(|l| !l.segs.is_empty() || !l.open.is_empty());
        out.insert(p.name.clone(), assemble(lanes));
    }
    out
}

/// Checks of the reading itself, run by the self-test: (what, passed).
pub fn selfcheck() -> Vec<(&'static str, bool)> {
    let line = |stage: &str, outcome: &str, start: &str, end: &str, more: &str| format!("{{\"run\":\"r\",\"stage\":\"{stage}\",\"outcome\":\"{outcome}\",\"provider\":\"claude\",\"model\":\"fable\",\"start\":\"2026-12-12T{start}Z\",\"end\":\"2026-12-12T{end}Z\",\"cost_usd\":0.5,\"in_tok\":100,\"out_tok\":20{more}}}");
    let text = [
        line("preflight", "success", "10:00:00", "10:00:10", ""),
        line("work", "process_failure", "10:01:00", "10:05:00", ""),
        line("work", "success", "10:06:00", "10:20:00", ",\"finished\":[\"task-a\"]"),
        line("between", "success", "10:21:00", "10:24:00", ""),
        line("work", "success", "10:25:00", "10:40:00", ",\"finished\":[\"task-b\"]"),
        line("signoff", "success", "10:41:00", "10:45:00", ",\"reopened\":1"),
        line("work", "success", "10:46:00", "10:50:00", ""),
    ]
    .join("\n");
    let (segs, open) = parse_run(&text);
    let h = assemble(vec![Lane { name: "Loop".into(), fork: false, segs, open: open.clone() }]);
    let a = h.by_task.get("task-a").cloned().unwrap_or_default();
    let b = h.by_task.get("task-b").cloned().unwrap_or_default();
    vec![
        ("a failed attempt and the work after it belong to the task that work finished", a.iter().filter(|s| s.phase == Phase::Work).count() == 2 && a.first().is_some_and(|s| !s.ok && s.name() == "Failed attempt")),
        ("the review between tasks belongs to the task before it", a.iter().any(|s| s.stage == "between") && !b.iter().any(|s| s.stage == "between")),
        ("a final review belongs to every task its run finished, and says it sent work back", a.iter().any(|s| s.stage == "signoff" && s.sent_back) && b.iter().any(|s| s.stage == "signoff")),
        ("work that finished nothing yet is what the run is on now", open.len() == 1 && open[0].task.is_none()),
        // text: a check's label
        ("a step's length and cost are read", a.iter().find(|s| s.ok && s.phase == Phase::Work).is_some_and(|s| (s.minutes() - 14.0).abs() < 0.01 && s.cost == 0.5 && s.tokens == 120 && s.agent == "claude:fable")),
    ]
}

#[cfg(test)]
mod tests {
    /// Reads a real project's records when COOP_GUI_HISTORY_DIR names one, and prints what it found.
    #[test]
    fn reads_a_real_project() {
        let Ok(dir) = std::env::var("COOP_GUI_HISTORY_DIR") else { return };
        let h = super::read(&dir, &[]);
        for lane in &h.lanes {
            println!("lane {}: {} stages, {} open", lane.name, lane.segs.len(), lane.open.len());
        }
        let mut tasks: Vec<_> = h.by_task.iter().collect();
        tasks.sort_by(|a, b| a.0.cmp(b.0));
        for (id, segs) in tasks.iter().take(6) {
            println!("{id}: {}", segs.iter().map(|s| format!("{} {:.0}m{}", s.name(), s.minutes(), if s.sent_back { " (sent back)" } else { "" })).collect::<Vec<_>>().join(", "));
        }
        println!("tasks with history: {}, typical: {:?} min", h.by_task.len(), h.typical_days().map(|d| (d * 1440.0).round()));
    }

    /// A second read parses only the run files that are new or changed, a file growing in place
    /// included, and the cache keeps only the newest 400 files a lane reads.
    #[test]
    fn unchanged_run_files_are_not_parsed_again() {
        use std::io::Write;
        let runs = std::env::temp_dir().join(format!("coop-gui-runs-{}", std::process::id()));
        std::fs::create_dir_all(&runs).unwrap();
        let line = |n: usize| {
            let m = n % 60;
            format!("{{\"stage\":\"work\",\"outcome\":\"success\",\"start\":\"2026-12-12T10:{m:02}:00Z\",\"end\":\"2026-12-12T10:{m:02}:30Z\"}}\n")
        };
        for n in 0..450 {
            std::fs::write(runs.join(format!("run-{n:03}.jsonl")), line(n)).unwrap();
        }
        let mut parsed = std::collections::HashMap::new();
        let lane = super::read_runs("Loop", false, &runs, 200, &mut parsed);
        assert_eq!((lane.segs.len(), parsed.len()), (400, 400));
        // What is cached is what a second read shows: blank it, and unchanged files stay blank.
        for p in parsed.values_mut() {
            p.segs.clear();
        }
        assert_eq!(super::read_runs("Loop", false, &runs, 200, &mut parsed).segs.len(), 0);
        // A run still writing stages grows in place, and is read again.
        let mut grows = std::fs::OpenOptions::new().append(true).open(runs.join("run-449.jsonl")).unwrap();
        grows.write_all(line(1).as_bytes()).unwrap();
        assert_eq!(super::read_runs("Loop", false, &runs, 200, &mut parsed).segs.len(), 2);
        std::fs::write(runs.join("run-450.jsonl"), line(2)).unwrap();
        let lane = super::read_runs("Loop", false, &runs, 200, &mut parsed);
        assert_eq!((lane.segs.len(), parsed.len()), (3, 400));
        std::fs::remove_dir_all(&runs).unwrap();
    }

    /// A folder no longer read, such as a fork that is gone, leaves the cache on the next pass.
    #[test]
    fn a_folder_no_longer_read_leaves_the_cache() {
        let root = std::env::temp_dir().join(format!("coop-gui-places-{}", std::process::id()));
        let (project, fork) = (root.join("p"), root.join("p-forks/f"));
        for dir in [&project, &fork] {
            std::fs::create_dir_all(dir.join(".agent/runs")).unwrap();
            let line = "{\"stage\":\"work\",\"start\":\"2026-12-12T10:00:00Z\",\"end\":\"2026-12-12T10:05:00Z\"}\n";
            std::fs::write(dir.join(".agent/runs/r.jsonl"), line).unwrap();
        }
        let text = |p: &std::path::Path| p.to_str().unwrap().to_string();
        let cached = |p: &std::path::Path| super::PARSED.lock().unwrap().contains_key(&p.join(".agent/runs"));
        let read = super::read_all(vec![("p".into(), text(&project), vec![("f".into(), text(&fork))])]);
        assert_eq!(read[0].1.lanes.len(), 2);
        assert!(cached(&project) && cached(&fork));
        super::read_all(vec![("p".into(), text(&project), vec![])]);
        assert!(cached(&project) && !cached(&fork));
        std::fs::remove_dir_all(&root).unwrap();
    }

    #[test]
    fn the_reading_holds() {
        for (what, passed) in super::selfcheck() {
            assert!(passed, "{what}");
        }
    }
}
