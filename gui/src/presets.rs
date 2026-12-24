//! Presets as the Settings window edits them: a lead agent, and the helpers it can call.
//! `coop __desktop-presets` reads and writes every file; the texts are only shown here.

use serde::{Deserialize, Serialize};
use serde_json::{Value, json};

/// One agent to run: a target of the preset's file.
#[derive(Clone, Default, PartialEq, Debug, Deserialize, Serialize)]
#[serde(default)]
pub struct Rung {
    pub agent: String,
    pub model: String,
    pub effort: String,
    pub fast: bool,
    /// The accounts the lead is held to. A helper has none.
    pub accounts: Vec<String>,
}

impl Rung {
    /// What the menus do not show: an account, or the fast mode.
    pub fn held(&self) -> Option<String> {
        let mut parts = Vec::new();
        if !self.accounts.is_empty() {
            parts.push(format!("account {}", self.accounts.join(", ")));
        }
        if self.fast {
            parts.push("fast".into());
        }
        (!parts.is_empty()).then(|| parts.join(", "))
    }
}

pub const ADVISES: &str = "consult";
pub const EDITS: &str = "delegate";
pub const INSIDE: &str = "native";

/// The lead, which has neither name nor mode, or one helper.
#[derive(Clone, Default, PartialEq, Debug, Deserialize, Serialize)]
#[serde(default)]
pub struct Role {
    pub name: String,
    pub mode: String,
    pub targets: Vec<Rung>,
    /// When the lead should call it, one hint each.
    pub when: Vec<String>,
    pub prompt: String,
    pub subagent: String,
}

#[derive(Clone, Default, PartialEq, Debug, Deserialize, Serialize)]
#[serde(default)]
pub struct Preset {
    pub name: String,
    /// The project whose repository has it, or empty for the person's own.
    pub folder: String,
    pub path: String,
    pub digest: String,
    pub lead: Role,
    pub roles: Vec<Role>,
    pub error: String,
}

impl Preset {
    pub fn key(&self) -> (String, String) {
        (self.folder.clone(), self.name.clone())
    }

    /// "Claude + 3 helpers".
    pub fn team(&self) -> String {
        let lead = self.lead.targets.first().map_or_else(|| "No lead".to_string(), |t| crate::setup::agent_name(&t.agent));
        match self.roles.len() {
            0 => lead,
            1 => format!("{lead} + 1 helper"),
            n => format!("{lead} + {n} helpers"),
        }
    }

    /// The form a command about this preset takes.
    pub fn form(&self) -> Value {
        json!({"folder": self.folder, "name": self.name, "digest": self.digest})
    }
}

/// What `coop __desktop-presets read` printed. None when it could not be read.
pub fn parse(answer: Option<Value>) -> Option<Vec<Preset>> {
    serde_json::from_value(answer?.get_mut("presets")?.take()).ok()
}

/// The hints as a person edits them, one to a line.
pub fn hints(when: &[String]) -> String {
    when.iter().map(|w| format!("- {w}")).collect::<Vec<_>>().join("\n")
}

pub fn read_hints(text: &str) -> Vec<String> {
    let bare = |line: &str| {
        let line = line.trim();
        line.strip_prefix("- ").or(line.strip_prefix("* ")).unwrap_or(if line == "-" { "" } else { line }).trim().to_string()
    };
    text.lines().map(bare).filter(|l| !l.is_empty()).collect()
}

/// What is wrong with a preset's name as typed. coop decides; this only says the usual reasons early.
pub fn name_fault(name: &str, taken: bool) -> Option<&'static str> {
    let starts = name.chars().next().is_none_or(|c| c.is_ascii_lowercase() || c.is_ascii_digit());
    match () {
        _ if taken => Some("There is a preset by this name already"),
        _ if !starts || !name.chars().all(|c| c.is_ascii_lowercase() || c.is_ascii_digit() || matches!(c, '.' | '_' | '-')) => {
            Some("Use lowercase letters, digits, dots, dashes and underscores")
        }
        _ => None,
    }
}

pub fn helper_fault(name: &str, taken: bool) -> Option<&'static str> {
    let starts = name.chars().next().is_none_or(|c| c.is_ascii_lowercase());
    match () {
        _ if taken => Some("There is a helper by this name already"),
        _ if !starts || !name.chars().all(|c| c.is_ascii_lowercase() || c.is_ascii_digit() || c == '-') => {
            Some("Use lowercase letters, digits and dashes, and start with a letter")
        }
        _ => None,
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn a_role_goes_back_as_it_came() {
        let out = json!({"presets": [{"name": "team", "folder": "/p", "path": "/p/x", "digest": "d",
            "lead": {"targets": [{"agent": "claude", "accounts": ["work"], "fast": true}], "prompt": "Lead."},
            "roles": [{"name": "critic", "mode": "native", "targets": [{"agent": "claude", "model": "opus", "effort": "max"}], "when": ["plans"], "prompt": "", "subagent": "mine"}]}]});
        let presets = parse(Some(out)).unwrap();
        let p = &presets[0];
        assert_eq!(p.team(), "Claude + 1 helper");
        assert_eq!(p.lead.targets[0].held().as_deref(), Some("account work, fast"));
        let role = serde_json::to_value(&p.roles[0]).unwrap();
        assert_eq!((role["subagent"].as_str(), role["targets"][0]["effort"].as_str()), (Some("mine"), Some("max")));
        assert!(parse(Some(json!({}))).is_none() && parse(None).is_none());
    }

    #[test]
    fn hints_read_back_however_they_are_typed() {
        let when = vec!["Hard bugs".to_string(), "- odd".to_string()];
        assert_eq!(read_hints(&hints(&when)), when);
        assert_eq!(read_hints("plans\n\n  * tests \n-\n"), ["plans", "tests"]);
    }

    #[test]
    fn names_say_what_is_wrong() {
        assert!(name_fault("two-reviewers", false).is_none() && name_fault("", false).is_none());
        assert!(name_fault("Two", false).is_some() && name_fault("-a", false).is_some() && name_fault("a b", false).is_some());
        assert!(helper_fault("1st", false).is_some() && helper_fault("tests", true).is_some());
    }
}
