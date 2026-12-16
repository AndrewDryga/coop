//! A project file edit and an access approval are distinct decisions. After a
//! save, always present the new approval document and wait for another click.
use super::{Part, Row, Session, State, rule_line};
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
    removed: Vec<Value>,
}

impl Settings {
    pub fn changed(&self) -> bool {
        !self.digest.is_empty()
    }

    pub fn changes(&self) -> Part {
        let mut rows = Vec::new();
        let mut change = |field: &str, before: &str, after: &str| {
            if before != after {
                for (mark, value) in [('-', before), ('+', after)] {
                    rows.push(Row { mark, depth: 0, text: format!("{field}: {value}") });
                }
            }
        };
        change("egress", &self.from_mode, &self.mode);
        change("network", &self.from_services.to_string(), &self.services.to_string());
        rows.extend(self.removed.iter().map(|r| Row { mark: '-', depth: 0, text: rule_line(r) }));
        Part { title: super::PROJECT_FILE.into(), rows, ..Default::default() }
    }

    pub fn simulated(doc: &Value) -> Self {
        let mode = doc["approve"]["mode"].as_str().unwrap_or("filtered");
        let mode = if mode == "none" { "offline" } else { mode }.to_string();
        Self { from_mode: mode.clone(), mode, services: true, from_services: true, digest: String::new(), removed: vec![] }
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
        serde_json::from_str(&out).map_err(|_| "Coop returned invalid network settings.".into())
    }

    pub(super) fn read_settings(&self) -> Result<Settings, String> {
        self.settings_command(&["net", "settings", "--json"])
    }

    pub fn preview_settings(self: &Arc<Self>, mode: String, services: bool) {
        let mut state = self.lock();
        if state.said_yes || state.done.is_some() || state.saving || state.editing.is_some() {
            return;
        }
        let Some(mut preview) = state.settings.clone() else { return };
        if self.dir.is_empty() {
            preview.digest = if mode != preview.from_mode || services != preview.from_services { "demo" } else { "" }.into();
            preview.mode = mode;
            preview.services = services;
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

    pub fn save_settings(self: &Arc<Self>, shown: &str) {
        let mut state = self.lock();
        if state.said_yes || state.done.is_some() || state.saving || state.editing.is_some() {
            return;
        }
        let Some(plan) = state.settings.clone().filter(|p| p.changed() && p.digest == shown) else { return };
        state.editing = Some("Saving settings…");
        let this = self.clone();
        std::thread::spawn(move || {
            let applied = if this.dir.is_empty() {
                let mode = if plan.mode == "offline" { "none" } else { &plan.mode };
                let mut doc = json!({"pending":false});
                if plan.mode != plan.from_mode {
                    doc = json!({"pending":true,"approve":{"mode":mode,"rules":[]},"approved":{"mode":plan.from_mode,"rules":[]},"digest":"simulated"});
                }
                let settings =
                    Settings { from_mode: plan.mode.clone(), from_services: plan.services, digest: String::new(), removed: vec![], ..plan };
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
                        Ok(doc) => state.doc = Some(doc),
                        Err(why) => state.failed = Some(why),
                    }
                }
            }
        });
    }
}
