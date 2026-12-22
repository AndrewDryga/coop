//! Switch an idle Super Agent through the running supervisor. Provider selection
//! acknowledges intent first. Only the replayed session's toolbar confirms readiness.
use super::*;

#[derive(Default, Debug, PartialEq)]
struct Target<'a> {
    provider: &'a str,
    account: &'a str,
    model: Option<&'a str>,
    effort: Option<&'a str>,
}

fn target(argv: &[String]) -> Option<Target<'_>> {
    if argv.len() != 5 || argv[0] != "coop" || argv[1] != "acp" || argv[2] != "--label" {
        return None;
    }
    target_from_spec(&argv[4])
}

fn target_from_spec(spec: &str) -> Option<Target<'_>> {
    let (spec, account) = spec.rsplit_once('@').unwrap_or((spec, "auto"));
    let (spec, effort) = spec.rsplit_once('/').map_or((spec, None), |(s, v)| (s, Some(v)));
    let (provider, model) = spec.split_once(':').map_or((spec, None), |(s, v)| (s, Some(v)));
    Some(Target { provider, account, model, effort })
}

fn option<'a>(options: &'a Value, id: &str) -> Option<&'a Value> {
    options.as_array()?.iter().find(|o| o["id"] == id)
}

fn current<'a>(options: &'a Value, id: &str) -> Option<&'a str> {
    option(options, id)?["currentValue"].as_str()
}

fn offered(options: &Value, id: &str, value: &str) -> bool {
    option(options, id).and_then(|o| o["options"].as_array()).is_some_and(|items| {
        items.iter().any(|o| o["value"] == value || o["options"].as_array().is_some_and(|group| group.iter().any(|o| o["value"] == value)))
    })
}

pub(super) struct Switch {
    pub(super) argv: Vec<String>,
    text: Option<String>,
    sent: Option<(i64, &'static str, String)>,
    replay: bool,
    requested: std::time::Instant,
    attempts: u8,
}

fn next<'a>(options: &Value, wanted: &Target<'a>) -> Result<Option<(&'static str, &'a str)>, ()> {
    if current(options, "coop_provider") != Some(wanted.provider) {
        return offered(options, "coop_provider", wanted.provider).then_some(Some(("coop_provider", wanted.provider))).ok_or(());
    }
    if current(options, "coop_account") != Some(wanted.account) {
        return Err(());
    }
    // Each agent names its effort option its own way.
    let effort = ["reasoning_effort", "thought_level"].into_iter().find(|id| option(options, id).is_some()).unwrap_or("effort");
    for (key, value) in [("model", wanted.model), (effort, wanted.effort)] {
        if let Some(value) = value
            && current(options, key) != Some(value)
        {
            // An effort the session's model does not take is not a failed switch: the session
            // keeps the level it runs at, which its menu shows. A model it lacks still is one.
            if key == effort && !offered(options, key, value) {
                continue;
            }
            return offered(options, key, value).then_some(Some((key, value))).ok_or(());
        }
    }
    Ok(None)
}

impl Thread {
    pub fn current_spec(&self) -> Spec {
        Spec { argv: locked(&self.command).clone(), ..self.spec.clone() }
    }

    pub fn check_switch(&self) {
        let Ok(mut guard) = self.wire.try_lock() else { return };
        if let Some(w) = guard.as_mut()
            && (w.switch.as_ref().is_some_and(|s| s.requested.elapsed().as_secs() >= 45)
                || w.changing_speed.as_ref().is_some_and(|s| s.requested.elapsed().as_secs() >= 45))
        {
            self.fail_switch(w);
        }
    }

    pub fn switching(&self) -> bool {
        self.wire.try_lock().is_ok_and(|wire| wire.as_ref().is_some_and(|w| w.switch.is_some() || w.changing_speed.is_some()))
    }

    pub fn matches_command(&self, spec: &Spec) -> bool {
        self.spec.dir == spec.dir && *locked(&self.command) == spec.argv
    }

    /// Return false before touching a session that needs a fresh launch. Presets,
    /// credential changes and resetting an explicit value use the normal handover.
    pub fn reuse(&self, spec: &Spec) -> bool {
        if !self.spec.project_agent
            || !spec.project_agent
            || self.spec.dir != spec.dir
            || self.spec.file != spec.file
            || self.state() != State::Waiting
            || self.closing.load(Ordering::Acquire)
        {
            return false;
        }
        let mut guard = locked(&self.wire);
        let Some(w) = guard.as_mut() else { return false };
        let command = locked(&self.command);
        let Some(wanted) = target(&spec.argv) else { return false };
        let Some(provider) = current(&w.options, "coop_provider") else { return false };
        let old = target(&command);
        let prior = w.previous_targets.get(wanted.provider).and_then(|v| target_from_spec(v));
        let previous = old.as_ref().filter(|o| o.provider == wanted.provider).or(prior.as_ref());
        if current(&w.options, "coop_preset").is_some_and(|p| p != "none")
            || current(&w.options, "coop_account") != Some(wanted.account)
            || (wanted.account != "auto" && wanted.provider != provider)
            || previous.is_some_and(|o| (o.model.is_some() && wanted.model.is_none()) || (o.effort.is_some() && wanted.effort.is_none()))
            || next(&w.options, &wanted).is_err()
        {
            return false;
        }
        if let Some(old) = old {
            w.previous_targets.insert(old.provider.into(), command[4].clone());
        }
        w.switch = Some(Switch {
            argv: spec.argv.clone(),
            text: None,
            sent: None,
            replay: false,
            requested: std::time::Instant::now(),
            attempts: 0,
        });
        true
    }

    pub(super) fn begin_switch(&self, text: String, child: &Arc<Mutex<std::process::Child>>) -> Option<String> {
        let mut guard = locked(&self.wire);
        let w = guard.as_mut().filter(|w| Arc::ptr_eq(&w.child, child))?;
        let Some(change) = &mut w.switch else { return Some(text) };
        change.text = Some(text);
        self.changing_target.store(true, Ordering::Release);
        if !self.spec.file.is_empty() && !self.checkpoint(None) {
            self.fail_switch(w);
            return None;
        }
        self.advance_switch(w)
    }

    fn fail_switch(&self, w: &mut Wire) {
        w.switch = None;
        w.changing_speed = None;
        crate::diagnostics::note(&self.spec.dir, "Agent switch", self.busy_for(), "Settings confirmation failed");
        self.mark_unsent();
        *locked(&self.cut) = Some("Agent settings were not confirmed. Try again to open a new session.".into());
        // The old session may already be on a different provider.
        locked(&self.session).clear();
        let _ = locked(&w.child).kill();
    }

    fn advance_switch(&self, w: &mut Wire) -> Option<String> {
        let mut change = w.switch.take()?;
        let wanted = target(&change.argv)?;
        if change.attempts > 3 {
            self.fail_switch(w);
            return None;
        }
        match next(&w.options, &wanted) {
            Ok(Some((key, value))) => {
                let id = self.ids.fetch_add(1, Ordering::Relaxed);
                let request = json!({"jsonrpc":"2.0","id":id,"method":"session/set_config_option",
                    "params":{"sessionId":locked(&self.session).clone(),"configId":key,"value":value}});
                change.sent = Some((id, key, value.to_owned()));
                change.attempts += 1;
                change.requested = std::time::Instant::now();
                w.switch = Some(change);
                if writeln!(w.stdin, "{request}").and_then(|_| w.stdin.flush()).is_err() {
                    self.fail_switch(w);
                }
                None
            }
            Ok(None) => {
                // The session keeps the answers of the model before: the new one is told it took over.
                let now = change.argv.last().map(|target| super::answers_now(target)).unwrap_or_default();
                change.text = change.text.map(|text| format!("{}\n\n{text}", now.trim_start()));
                *locked(&self.command) = change.argv;
                self.changing_target.store(false, Ordering::Release);
                *locked(&self.usage) = Default::default();
                // Keep the pending user row last so cancellation can still mark it unsent.
                *locked(&self.handed) = None;
                crate::diagnostics::note(&self.spec.dir, "Agent switch", self.busy_for(), "Confirmed");
                change.text
            }
            Err(()) => {
                self.fail_switch(w);
                None
            }
        }
    }

    pub(super) fn switch_response(&self, v: &Value, options: Option<&Value>) -> Option<String> {
        let mut guard = locked(&self.wire);
        let w = guard.as_mut()?;
        if w.switch.is_none() && options.is_none() {
            return None;
        }
        let update = v["method"] == "session/update" && v["params"]["sessionId"].as_str() == Some(locked(&self.session).as_str());
        let response = v.get("method").is_none();
        let expected = response
            && v["id"].as_i64().is_some_and(|id| {
                matches!(id, 2 | 3)
                    || w.changing_speed.as_ref().is_some_and(|change| change.id == id)
                    || w.switch.as_ref().and_then(|s| s.sent.as_ref()).is_some_and(|sent| sent.0 == id)
            });
        // While a tier is changing, only its own confirmed reply can replace
        // the previous tier. A failed switch must not look successful on retry.
        let confirmed = w
            .changing_speed
            .as_ref()
            .is_none_or(|change| response && v["id"].as_i64() == Some(change.id) && v.get("error").is_none() && change.confirmed(options));
        if let Some(options) = options.filter(|_| confirmed && (expected || update)) {
            w.options = options.clone();
            w.speeds = Speeds::read(options);
        }
        let change = w.switch.as_mut()?;
        let (request, key, value) = change.sent.as_ref()?;
        if change.replay {
            if !update || v["params"]["update"]["sessionUpdate"] != "config_option_update" || options.is_none() {
                return None;
            }
        } else if !response || v["id"].as_i64() != Some(*request) {
            return None;
        }
        if v.get("error").is_some() || options.is_none() || current(&w.options, key) != Some(value.as_str()) {
            self.fail_switch(w);
            return None;
        }
        if *key == "coop_provider" && !change.replay {
            change.replay = true;
            return None;
        }
        change.sent = None;
        change.replay = false;
        self.advance_switch(w)
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn switching_requires_provider_then_model_then_effort_and_never_assumes_an_account() {
        let argv = ["coop", "acp", "--label", "Super Agent", "codex:m/high"].map(String::from);
        let goal = target(&argv).unwrap();
        let mut toolbar = json!([
            {"id":"coop_provider","currentValue":"claude","options":[{"value":"codex"}]},
            {"id":"coop_account","currentValue":"auto"},
            {"id":"model","currentValue":"x","options":[{"value":"m"}]},
            {"id":"reasoning_effort","currentValue":"low","options":[{"value":"high"}]}
        ]);
        assert_eq!(next(&toolbar, &goal), Ok(Some(("coop_provider", "codex"))));
        toolbar[0]["currentValue"] = json!("codex");
        assert_eq!(next(&toolbar, &goal), Ok(Some(("model", "m"))));
        toolbar[2]["currentValue"] = json!("m");
        assert_eq!(next(&toolbar, &goal), Ok(Some(("reasoning_effort", "high"))));
        toolbar[3]["currentValue"] = json!("high");
        assert_eq!(next(&toolbar, &goal), Ok(None));
        toolbar[1]["currentValue"] = json!("personal");
        assert!(next(&toolbar, &goal).is_err());
    }

    #[test]
    fn an_effort_the_session_does_not_offer_is_no_failed_switch() {
        // A model on another server offers three levels; the target was picked with a fourth.
        let argv = ["coop", "acp", "--label", "Super Agent", "codex:glm-latest/xhigh@openrouter"].map(String::from);
        let goal = target(&argv).unwrap();
        let mut toolbar = json!([
            {"id":"coop_provider","currentValue":"codex","options":[{"value":"codex"}]},
            {"id":"coop_account","currentValue":"openrouter"},
            {"id":"model","currentValue":"deepseek-flash-latest","options":[{"value":"glm-latest"}]},
            {"id":"reasoning_effort","currentValue":"medium","options":[{"value":"low"},{"value":"medium"},{"value":"high"}]}
        ]);
        assert_eq!(next(&toolbar, &goal), Ok(Some(("model", "glm-latest"))));
        toolbar[2]["currentValue"] = json!("glm-latest");
        assert_eq!(next(&toolbar, &goal), Ok(None));
        // A model it lacks is still refused.
        toolbar[2]["currentValue"] = json!("other");
        toolbar[2]["options"] = json!([{"value":"other"}]);
        assert!(next(&toolbar, &goal).is_err());
    }
}
