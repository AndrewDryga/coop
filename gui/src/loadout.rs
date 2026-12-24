//! What agents are given besides their project: MCP servers and SSH servers, with what co:op counted
//! of their use, and skills. `coop __desktop-loadout` prints all of it; the forms go back to
//! `coop __desktop-mcp`, `-ssh` and `-skills` on standard input, since a token has no place in an
//! argument.

use std::io::Write;
use std::process::{Command, Stdio};
use std::time::SystemTime;

use serde_json::Value;

use crate::live;
use crate::model::parse_time;

/// One thing's use by the hour, as co:op counted or logged it.
#[derive(Clone, Default, PartialEq, Debug)]
pub struct Use {
    /// The start of an hour, with what was let through and what was refused in it.
    pub hours: Vec<(SystemTime, u64, u64)>,
    pub last: Option<SystemTime>,
    pub last_refused: Option<SystemTime>,
}

impl Use {
    /// How many uses were counted since an older reading. Hours that left the record take nothing away.
    pub fn since(&self, old: Option<&Use>) -> u64 {
        let had = |at| old.and_then(|o| o.hours.iter().find(|h| h.0 == at)).map_or(0, |h| h.1);
        self.hours.iter().map(|h| h.1.saturating_sub(had(h.0))).sum()
    }
}

#[derive(Clone, Copy, Default, PartialEq, Debug)]
pub enum Token {
    #[default]
    None,
    Saved,
    /// The file names a variable that holds nothing: the server cannot be used.
    Missing,
    /// It signs in in a way only the file can change.
    Own,
}

/// A server of the person's own MCP file.
#[derive(Clone, Default, PartialEq, Debug)]
pub struct McpServer {
    pub name: String,
    pub url: String,
    /// Its command line, when it is a program in the box.
    pub program: String,
    pub token: Token,
    pub counted: bool,
    pub testable: bool,
    pub all: bool,
    /// The projects that get it, as coop names them.
    pub projects: Vec<String>,
}

#[derive(Clone, Default, PartialEq, Debug)]
pub struct SshHost {
    pub host: String,
    pub port: u16,
    pub user: String,
    pub key: String,
    pub host_key: String,
    pub approved: bool,
    /// The key and the server's identity the approval holds.
    pub use_key: String,
    pub identity: Vec<String>,
}

impl SshHost {
    pub fn address(&self) -> String {
        format!("{}:{}", self.host, self.port)
    }

    /// The address as a person writes it: the port only when it is not the usual one.
    pub fn shown(&self) -> String {
        if self.port == 22 { self.host.clone() } else { self.address() }
    }
}

/// A skill of the person's library, or one a project keeps in its own repository.
#[derive(Clone, Default, PartialEq, Debug)]
pub struct Skill {
    pub name: String,
    pub when: String,
    /// The site it was imported from, the commit and the page that shows it there.
    pub from: String,
    pub commit: String,
    pub link: String,
    pub all: bool,
    pub projects: Vec<String>,
    /// The one project in `projects` keeps it in its repository.
    pub own: bool,
}

/// One more file of a skill.
#[derive(Clone, Default, PartialEq, Debug)]
pub struct SkillFile {
    pub path: String,
    pub script: bool,
    /// None when it is no text.
    pub text: Option<String>,
    pub hidden: bool,
}

/// A whole skill as a person reads it.
#[derive(Clone, Default, PartialEq, Debug)]
pub struct SkillText {
    /// Its folder at the address it was found at.
    pub path: String,
    pub name: String,
    pub when: String,
    pub body: String,
    /// Its SKILL.md as it is.
    pub text: String,
    pub files: Vec<SkillFile>,
    pub digest: String,
    /// `text` has characters a person cannot see.
    pub hidden: bool,
    /// Changed here since it was imported.
    pub edited: bool,
    pub error: String,
}

/// What one project's own file asks for.
#[derive(Clone, Default, PartialEq, Debug)]
pub struct ProjectLoadout {
    pub folder: String,
    /// The project as coop names it, in the counts and in the shared servers' lists.
    pub name: String,
    pub digest: String,
    pub ssh: Vec<SshHost>,
    /// Its own MCP servers, as (name, program).
    pub mcp: Vec<(String, String)>,
    pub mcp_waits: bool,
    pub error: String,
}

#[derive(Clone, PartialEq, Debug)]
pub struct SshRefusal {
    pub project: String,
    pub what: String,
    pub reason: String,
    pub count: u64,
    pub last: Option<SystemTime>,
}

#[derive(Clone, Default, PartialEq, Debug)]
pub struct Loadout {
    pub loaded: bool,
    pub servers: Vec<McpServer>,
    pub digest: String,
    /// Why the MCP file could not be read, in coop's words.
    pub error: String,
    /// Requests by server name; one a project file declares is `<project>#<name>`.
    pub mcp: Vec<(String, Use)>,
    /// Sign-ins by project and server address.
    pub ssh: Vec<(String, String, Use)>,
    pub refused: Vec<SshRefusal>,
    pub projects: Vec<ProjectLoadout>,
    pub skills: Vec<Skill>,
    pub skills_digest: String,
    pub skills_error: String,
}

impl Loadout {
    pub fn project(&self, folder: &str) -> Option<&ProjectLoadout> {
        self.projects.iter().find(|p| p.folder == folder)
    }

    pub fn mcp_use(&self, name: &str) -> Option<&Use> {
        self.mcp.iter().find(|(n, _)| n == name).map(|(_, u)| u)
    }
}

fn text(v: &Value, key: &str) -> String {
    // Whole: a save sends most of these back. The page draws them clipped, as plain text only.
    v[key].as_str().unwrap_or("").to_string()
}

fn list<'a>(v: &'a Value, key: &str) -> &'a [Value] {
    v[key].as_array().map(Vec::as_slice).unwrap_or(&[])
}

fn words(v: &Value, key: &str) -> Vec<String> {
    list(v, key).iter().filter_map(Value::as_str).map(str::to_string).collect()
}

fn usage(v: &Value) -> Use {
    let time = |key: &str| v[key].as_str().and_then(parse_time);
    let hours = list(v, "hours").iter().filter_map(|h| Some((parse_time(h["at"].as_str()?)?, h["uses"].as_u64().unwrap_or(0), h["refused"].as_u64().unwrap_or(0)))).collect();
    Use { hours, last: time("last_use"), last_refused: time("last_refused") }
}

/// Reads what `coop __desktop-loadout` printed. None when it is no such answer.
pub fn parse(out: &str) -> Option<Loadout> {
    let v: Value = serde_json::from_str(out).ok()?;
    v["version"].as_u64().filter(|n| *n == 1)?;
    let servers = list(&v, "servers").iter().map(|s| McpServer {
        name: text(s, "name"),
        url: text(s, "url"),
        program: text(s, "program"),
        token: match s["token"].as_str() {
            Some("saved") => Token::Saved,
            Some("missing") => Token::Missing,
            Some("own") => Token::Own,
            _ => Token::None,
        },
        counted: s["counted"] == true,
        testable: s["testable"] == true,
        all: s["all"] == true,
        projects: words(s, "projects"),
    });
    let projects = list(&v, "projects").iter().map(|p| ProjectLoadout {
        folder: text(p, "folder"),
        name: text(p, "name"),
        digest: text(p, "digest"),
        ssh: list(p, "ssh")
            .iter()
            .map(|h| SshHost {
                host: text(h, "host"),
                port: h["port"].as_u64().and_then(|n| u16::try_from(n).ok()).unwrap_or(22),
                user: text(h, "user"),
                key: text(h, "key"),
                host_key: text(h, "host_key"),
                approved: h["approved"] == true,
                use_key: text(h, "use_key"),
                identity: words(h, "identity"),
            })
            .collect(),
        mcp: list(p, "mcp").iter().map(|s| (text(s, "name"), text(s, "program"))).collect(),
        mcp_waits: p["mcp_waits"] == true,
        error: text(p, "error"),
    });
    let mut mcp: Vec<(String, Use)> = v["mcp"].as_object().map(|all| all.iter().map(|(name, u)| (name.clone(), usage(u))).collect()).unwrap_or_default();
    mcp.sort_by(|a, b| a.0.cmp(&b.0));
    Some(Loadout {
        loaded: true,
        servers: servers.collect(),
        digest: text(&v, "servers_digest"),
        error: text(&v, "servers_error"),
        mcp,
        ssh: list(&v, "ssh").iter().map(|u| (text(u, "project"), text(u, "server"), usage(u))).collect(),
        refused: list(&v, "ssh_refused")
            .iter()
            .map(|r| SshRefusal {
                project: text(r, "project"),
                what: text(r, "what"),
                reason: text(r, "reason"),
                count: r["count"].as_u64().unwrap_or(1),
                last: r["last"].as_str().and_then(parse_time),
            })
            .collect(),
        projects: projects.collect(),
        skills: list(&v, "skills")
            .iter()
            .map(|s| Skill {
                name: text(s, "name"),
                when: text(s, "when"),
                from: text(s, "from"),
                commit: text(s, "commit"),
                link: text(s, "link"),
                all: s["all"] == true,
                projects: words(s, "projects"),
                own: s["own"] == true,
            })
            .collect(),
        skills_digest: text(&v, "skills_digest"),
        skills_error: text(&v, "skills_error"),
    })
}

/// The skills `coop __desktop-skills` read or found, with the commit they are at, or why not.
pub fn skill_texts(answer: Option<Value>) -> Result<(String, Vec<SkillText>), String> {
    let v = answer.unwrap_or_default();
    let why = text(&v, "error");
    if !why.is_empty() || !v["skills"].is_array() {
        return Err(if why.is_empty() { "co:op could not read this.".into() } else { why.chars().take(300).collect() });
    }
    let skills = list(&v, "skills").iter().map(|s| SkillText {
        path: text(s, "path"),
        name: text(s, "name"),
        when: text(s, "when"),
        body: text(s, "body"),
        text: text(s, "text"),
        files: list(s, "files")
            .iter()
            .map(|f| SkillFile { path: text(f, "path"), script: f["script"] == true, text: (f["plain"] == true).then(|| text(f, "text")), hidden: f["hidden"] == true })
            .collect(),
        digest: text(s, "digest"),
        hidden: s["hidden"] == true,
        edited: s["edited"] == true,
        error: text(s, "error"),
    });
    Ok((text(&v, "commit"), skills.collect()))
}

/// A form's bytes on their way to coop. They can hold a token, so they are overwritten when dropped
/// and never printed.
pub struct Body(Vec<u8>);

impl Body {
    pub fn new(form: &Value) -> Self {
        Body(form.to_string().into_bytes())
    }

    /// The form with a token beside its other fields. The token is written into the one buffer, which
    /// is large enough to never move.
    pub fn with_token(form: &Value, token: &str) -> Self {
        let mut out = Vec::with_capacity(form.to_string().len() + token.len() * 6 + 32);
        out.extend_from_slice(form.to_string().trim_end_matches('}').as_bytes());
        out.extend_from_slice(br#","token":"#);
        let _ = serde_json::to_writer(&mut out, token);
        out.push(b'}');
        Body(out)
    }
}

impl Drop for Body {
    fn drop(&mut self) {
        crate::views::secrets::wipe(&mut self.0);
    }
}

/// Runs one of coop's desktop commands with a form on its standard input, in `dir` when one is given.
/// Blocking: call it on the background executor.
pub fn ask(command: &str, what: &str, dir: Option<&str>, body: Option<Body>) -> Option<Value> {
    use std::os::unix::process::CommandExt;
    let mut cmd = Command::new(live::find("coop"));
    cmd.args([command, what])
        .env("PATH", live::child_path())
        .env("NO_COLOR", "1")
        .stdin(if body.is_some() { Stdio::piped() } else { Stdio::null() })
        .stdout(Stdio::piped())
        .stderr(Stdio::null());
    if let Some(dir) = dir {
        cmd.current_dir(dir);
    }
    // SAFETY: only setsid runs between fork and exec, and it is async-signal-safe.
    unsafe {
        cmd.pre_exec(|| {
            libc::setsid();
            Ok(())
        });
    }
    let mut child = cmd.spawn().ok()?;
    if let Some(body) = body {
        let _ = child.stdin.take()?.write_all(&body.0);
    }
    let out = child.wait_with_output().ok()?;
    serde_json::from_slice(&out.stdout).ok()
}

/// An MCP server an agent asked for in a conversation. Every part is the agent's text.
#[derive(Clone, PartialEq, Debug)]
pub struct Asked {
    pub name: String,
    pub url: String,
    pub why: String,
}

/// Reads `<name> <address> <reason>`. A name or an address co:op would not show whole and plain
/// is no offer: only `https`, a public host name, and characters that read as they are.
pub fn asked(about: &str) -> Option<Asked> {
    let mut words = about.trim().splitn(3, char::is_whitespace);
    let (name, url, why) = (words.next()?, words.next()?, words.next().unwrap_or("").trim());
    let named = !name.is_empty() && name.len() <= 64 && name.chars().all(|c| c.is_ascii_alphanumeric() || matches!(c, '-' | '_'));
    let rest = url.strip_prefix("https://")?;
    let place = rest.split(['/', '?']).next().unwrap_or("");
    let (host, port) = place.split_once(':').map_or((place, None), |(h, p)| (h, Some(p)));
    let labels: Vec<&str> = host.split('.').collect();
    let label = |l: &&str| !l.is_empty() && l.chars().all(|c| c.is_ascii_lowercase() || c.is_ascii_digit() || c == '-');
    let last = labels.last().copied().unwrap_or("");
    let public = labels.len() > 1 && labels.iter().all(label) && last.starts_with(|c: char| c.is_ascii_lowercase()) && !matches!(last, "local" | "localhost" | "localdomain" | "internal" | "lan" | "home");
    let plain = url.len() <= 300 && rest.chars().all(|c| c.is_ascii_alphanumeric() || "-._~/:?=&%+,".contains(c));
    let ported = port.is_none_or(|p| p.bytes().all(|b| b.is_ascii_digit()) && p.parse::<u16>().is_ok_and(|p| p > 0));
    let why: String = why.chars().filter(|c| !c.is_control()).take(300).collect();
    let why = crate::model::shown_line(&why).into_owned();
    (named && public && plain && ported).then(|| Asked { name: name.into(), url: url.into(), why })
}

/// How a save ended.
#[derive(Clone, PartialEq, Debug)]
pub enum Saved {
    Done,
    /// The file is no longer the one the form was drawn from.
    Changed,
    Refused(String),
}

pub fn saved(answer: Option<Value>) -> Saved {
    let answer = answer.unwrap_or_default();
    match (answer["saved"].as_bool(), answer["changed"].as_bool(), text(&answer, "error")) {
        (Some(true), ..) => Saved::Done,
        (_, Some(true), _) => Saved::Changed,
        (_, _, why) if !why.is_empty() => Saved::Refused(why.chars().take(300).collect()),
        _ => Saved::Refused("co:op could not save this. Nothing was written.".into()),
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn reads_what_coop_prints() {
        let out = r#"{"version":1,"mcp":{"sentry":{"uses":3,"refused":1,"last_use":"2026-12-23T10:00:00Z","hours":[{"at":"2026-12-23T10:00:00Z","uses":3,"refused":1}]}},
            "ssh":[{"project":"/p/a","server":"h:22","uses":1,"refused":0}],"ssh_refused":[{"project":"/p/a","what":"root@h","reason":"No.","count":2,"last":"2026-12-23T10:00:00Z"}],
            "servers":[{"name":"sentry","url":"https://mcp.sentry.dev/mcp","token":"saved","counted":true,"testable":true,"all":false,"projects":["/p/a"]}],"servers_digest":"d",
            "projects":[{"folder":"/p/a","name":"/p/a","digest":"x","ssh":[{"host":"h","port":2222,"approved":true}],"mcp":[{"name":"db","program":"npx db"}],"mcp_waits":true}]}"#;
        let l = parse(out).unwrap();
        assert_eq!(l.mcp_use("sentry").unwrap().hours[0].1, 3);
        assert_eq!((l.servers[0].token, l.servers[0].projects.len(), l.digest.as_str()), (Token::Saved, 1, "d"));
        let p = l.project("/p/a").unwrap();
        assert_eq!((p.ssh[0].shown().as_str(), p.mcp[0].1.as_str(), p.mcp_waits), ("h:2222", "npx db", true));
        assert_eq!(l.refused[0].count, 2);
        assert!(parse("{}").is_none() && parse("no").is_none());
    }

    #[test]
    fn new_uses_are_counted_by_the_hour() {
        let at = |h: u64| SystemTime::UNIX_EPOCH + std::time::Duration::from_secs(h * 3600);
        let used = |hours: &[(u64, u64)]| Use { hours: hours.iter().map(|h| (at(h.0), h.1, 0)).collect(), ..Default::default() };
        let old = used(&[(1, 90), (5, 2)]);
        assert_eq!(used(&[(5, 4), (6, 1)]).since(Some(&old)), 3);
        assert_eq!((old.since(Some(&old)), old.since(None)), (0, 92));
    }

    #[test]
    fn reads_skills_and_why_there_are_none() {
        let l = parse(r#"{"version":1,"skills":[{"name":"release","when":"Cut one","from":"github.com/acme/s","commit":"4f2a","all":true,"projects":[]},{"name":"style","own":true,"projects":["/p/a"]}],"skills_digest":"k"}"#).unwrap();
        assert_eq!((l.skills[0].all, l.skills[1].own, l.skills_digest.as_str()), (true, true, "k"));
        let (commit, found) = skill_texts(serde_json::from_str(r#"{"commit":"4f2a","skills":[{"path":"a","name":"a","text":"T","files":[{"path":"x.sh","script":true,"plain":true,"text":"run"},{"path":"x.png"}],"digest":"d"}]}"#).ok()).unwrap();
        assert_eq!((commit.as_str(), found[0].files[0].script, found[0].files[0].text.as_deref(), found[0].digest.as_str()), ("4f2a", true, Some("run"), "d"));
        assert_eq!(found[0].files[1].text, None);
        assert_eq!(skill_texts(Some(serde_json::json!({"skills": [], "error": "Gone."}))), Err("Gone.".into()));
        assert!(skill_texts(None).is_err());
    }

    #[test]
    fn a_token_stays_one_json_string() {
        let body = Body::with_token(&serde_json::json!({"name": "a"}), "x\"},{\n");
        let v: Value = serde_json::from_slice(&body.0).unwrap();
        assert_eq!((v["name"].as_str(), v["token"].as_str()), (Some("a"), Some("x\"},{\n")));
    }

    #[test]
    fn an_answer_that_is_not_one_saved_nothing() {
        assert_eq!(saved(Some(serde_json::json!({"saved": true}))), Saved::Done);
        assert_eq!(saved(Some(serde_json::json!({"saved": false, "changed": true, "error": "x"}))), Saved::Changed);
        assert!(matches!(saved(None), Saved::Refused(_)));
    }

    #[test]
    fn an_offered_server_is_read_only_when_its_address_reads_as_it_is() {
        let good = asked("linear https://mcp.linear.app/mcp I need the ticket").unwrap();
        assert_eq!((good.name.as_str(), good.url.as_str(), good.why.as_str()), ("linear", "https://mcp.linear.app/mcp", "I need the ticket"));
        assert!(asked("a https://x.example.com:8443/mcp?project=1").is_some());
        assert_eq!(asked("a https://x.example.com/ no\u{202e}w").unwrap().why, "no<U+202E>w");
        for bad in [
            "linear",
            "linear http://mcp.linear.app/mcp",
            "linear https://mcp.linear.app@evil.example/mcp",
            "linear https://localhost/mcp",
            "linear https://127.0.0.1/mcp",
            "linear https://localhost.localdomain/mcp",
            "linear https://mcp.linear.app:+443/mcp",
            "linear https://printer.local/mcp",
            "linear https://[::1]/mcp",
            "linear https://mcp.lin\u{435}ar.app/mcp",
            "linear https://mcp.linear.app\\@evil.example/",
            "linear https://mcp.linear.app/#x",
            "linear https://mcp.linear.app:0/mcp",
            "li/near https://mcp.linear.app/mcp",
            "linear https://.app/mcp",
        ] {
            assert_eq!(asked(bad), None, "{bad}");
        }
    }
}
