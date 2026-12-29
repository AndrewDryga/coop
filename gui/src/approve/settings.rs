//! Only an explicit combined click can answer a mode review. The file edit
//! and the permission it previews each have their own host-checked digest.
use super::{Session, State, rule_line};
use serde::Deserialize;
use serde_json::{Value, json};
use std::sync::Arc;

#[derive(Clone, Deserialize)]
pub struct Settings {
    pub mode: String,
    pub services: bool,
    pub from_mode: String,
    pub from_services: bool,
    #[serde(default)]
    pub digest: String,
    #[serde(default)]
    approval_digest: String,
    #[serde(default)]
    removed: Vec<Value>,
}

impl Settings {
    pub fn changed(&self) -> bool {
        !self.digest.is_empty()
    }

    pub fn approval_digest(&self) -> Option<&str> {
        (self.changed() && self.mode != self.from_mode && !self.approval_digest.is_empty()).then_some(&self.approval_digest)
    }

    pub(super) fn approval_mode(&self) -> &str {
        if self.mode == "offline" { "none" } else { &self.mode }
    }

    fn matches_review(&self, saved: &Settings, doc: &Value) -> bool {
        // The digest covers grants. Check the service toggle separately and
        // leave diagnostics or unfamiliar review fields for the full panel.
        saved.mode == self.mode
            && saved.services == self.services
            && doc["version"] == 2
            && doc["project"].as_str().is_some_and(|p| !p.is_empty())
            && super::pending(doc)
            && doc["digest"] == self.approval_digest
            && doc["approve"] == json!({"mode":self.approval_mode(),"rules":[]})
            && doc.as_object().is_some_and(|obj| {
                obj.keys().all(|key| matches!(key.as_str(), "version" | "project" | "pending" | "why" | "approved" | "approve" | "digest" | "hidden_files" | "more_hidden_files" | "hidden_files_error" | "hidden_files_error_reason"))
            })
    }

    pub fn changes(&self) -> impl Iterator<Item = (&'static str, &str, &str)> {
        let flag = |on| if on { "true" } else { "false" };
        [("egress", self.from_mode.as_str(), self.mode.as_str()), ("network", flag(self.from_services), flag(self.services))]
            .into_iter()
            .filter(|(_, before, after)| before != after)
    }

    pub fn removed_rules(&self) -> impl ExactSizeIterator<Item = String> + '_ {
        self.removed.iter().map(rule_line)
    }

    pub fn simulated(doc: &Value) -> Self {
        let mode = doc["approve"]["mode"].as_str().unwrap_or("filtered");
        let mode = if mode == "none" { "offline" } else { mode }.to_string();
        Self {
            from_mode: mode.clone(),
            mode,
            services: true,
            from_services: true,
            digest: String::new(),
            approval_digest: String::new(),
            removed: vec![],
        }
    }
}

impl Session {
    fn settings_command(&self, args: &[&str]) -> Result<Settings, String> {
        let (ok, out, err) = self.coop(args).map_err(|e| e.to_string())?;
        if !ok {
            return Err(
                crate::model::command_failure(out.as_bytes(), err.as_bytes()).unwrap_or_else(|| "Could not read project settings.".into())
            );
        }
        serde_json::from_str(&out).map_err(|_| "co:op returned invalid network settings.".into())
    }

    pub(super) fn read_settings(&self) -> Result<Settings, String> {
        self.settings_command(&["net", "settings", "--json"])
    }

    pub fn preview_settings(self: &Arc<Self>, mode: String, services: bool) {
        let mut state = self.lock();
        if state.said_yes || state.done.is_some() || state.saving || state.editing.is_some() || state.failed.is_some() {
            return;
        }
        let Some(mut preview) = state.settings.clone() else { return };
        if self.dir.is_empty() {
            preview.digest = if mode != preview.from_mode || services != preview.from_services { "demo" } else { "" }.into();
            preview.mode = mode;
            preview.services = services;
            preview.approval_digest =
                if state.doc.as_ref().is_some_and(|doc| !super::pending(doc) || super::offers_rules(doc)) { "simulated" } else { "" }
                    .into();
            preview.removed = state
                .doc
                .as_ref()
                .and_then(|doc| doc["approve"]["rules"].as_array())
                .into_iter()
                .flatten()
                .filter(|rule| preview.mode != "filtered" || (!services && !rule["to"]["service"].is_null()))
                .cloned()
                .collect();
            state.settings = Some(preview);
            return;
        }
        state.editing = Some("Previewing settings…");
        let this = self.clone();
        std::thread::spawn(move || {
            let result = this.settings_command(&["net", "settings", "--json", &mode, if services { "on" } else { "off" }]);
            let mut state = this.lock();
            state.editing = None;
            match result {
                Ok(next) => {
                    state.settings = Some(next);
                }
                Err(why) => {
                    state.failed = Some(why);
                    state.settings = None;
                    state.done = Some(false);
                }
            }
        });
    }

    pub fn save_settings(self: &Arc<Self>, shown: &str, approve: Option<&str>) {
        let mut state = self.lock();
        if state.said_yes || state.done.is_some() || state.saving || state.editing.is_some() || state.failed.is_some() {
            return;
        }
        let Some(plan) = state.settings.clone().filter(|p| p.changed() && p.digest == shown) else { return };
        if approve.is_some() && approve != plan.approval_digest() {
            return;
        }
        let combined = approve.is_some();
        state.editing = Some("Saving settings…");
        let this = self.clone();
        std::thread::spawn(move || {
            let applied = if this.dir.is_empty() {
                let mut doc = json!({"pending":false});
                if plan.mode != plan.from_mode {
                    doc = json!({"version":2,"project":this.project,"pending":true,"approve":{"mode":plan.approval_mode(),"rules":[]},"approved":{"mode":plan.from_mode,"rules":[]},"digest":"simulated"});
                }
                let settings = Settings {
                    from_mode: plan.mode.clone(),
                    from_services: plan.services,
                    digest: String::new(),
                    removed: vec![],
                    ..plan.clone()
                };
                Ok((Ok(doc), Ok(settings)))
            } else {
                this.settings_command(&["net", "settings", "--apply", &plan.digest, &plan.mode, if plan.services { "on" } else { "off" }])
                    .map(|_| (this.read_review(), this.read_settings()))
            };
            let mut state = this.lock();
            *state = State::default();
            match applied {
                Err(why) => state.failed = Some(why),
                Ok((doc, settings)) => {
                    state.settings_saved = true;
                    state.earlier.push("Settings saved to .agent/project.yaml".into());
                    state.settings = settings.ok();
                    match doc {
                        Ok(doc) if combined && state.settings.as_ref().is_some_and(|saved| plan.matches_review(saved, &doc)) => {
                            state.doc = Some(doc);
                            state.said_yes = true;
                            state.settings = Some(plan);
                            drop(state);
                            this.save_when_answered();
                        }
                        Ok(doc) => state.doc = Some(doc),
                        Err(why) => state.failed = Some(why),
                    }
                }
            }
        });
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn the_same_digest_is_insufficient_when_settings_or_review_require_attention() {
        let mut plan: Settings = serde_json::from_value(json!({
            "mode":"offline", "from_mode":"open", "services":true, "from_services":true, "digest":"edit"
        }))
        .unwrap();
        assert!(plan.approval_digest().is_none(), "old CLI only offers a file edit");
        plan.approval_digest = "permission".into();
        let doc = json!({"version":2,"project":"/p","pending":true,"approve":{"mode":"none","rules":[]},"digest":"permission"});
        let mut saved = Settings::simulated(&doc);
        assert!(plan.matches_review(&saved, &doc));
        saved.services = false;
        assert!(!plan.matches_review(&saved, &doc));
        saved.services = true;
        for key in ["needs_terminal", "uses_problem", "ssh_not_approved", "service_rules", "version"] {
            let mut changed = doc.clone();
            changed[key] = json!("other");
            assert!(!plan.matches_review(&saved, &changed), "{key}");
        }
    }
}
