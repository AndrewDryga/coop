//! The one network rule a person may add from the app, and coop's rules in words.
//!
//! The app never composes a rule. coop drafts it: `coop net blocked --json` prints the rule for
//! a blocked host or address, and `coop approve --json` names a project service that has no
//! port. The person types only the port. `Draft` keeps coop's first two lines byte for byte and
//! writes the typed port, re-formatted from a number, as the only thing inside `ports: [..]`.
//! `coop net settings` then previews that exact text, and `checked_preview` refuses a preview
//! that names any other rule. coop refuses text that is not its own canonical form, so a
//! mistake here fails closed.

use std::net::Ipv4Addr;

use serde_json::Value;

/// Said once wherever a rule for an address or a range waits for the person, word for word as
/// `coop approve` prints it.
pub const ADDRESS_SENTENCE: &str =
    "A rule for an address allows every service at that address on its ports. Coop cannot check a name or what is sent.";

/// Said under a range that reaches a private network.
pub const PRIVATE_SENTENCE: &str = "It includes private network addresses, such as a home router.";

/// Where a rule goes, as coop's JSON names it.
#[derive(Clone, Debug, PartialEq, Eq)]
pub enum To {
    /// A host name, allowed by its TLS server name.
    Name(String),
    /// An IPv4 address and its prefix length: 32 for one address.
    Range(Ipv4Addr, u8),
    /// One of the project's Compose services, by its label.
    Service(String),
    /// Anything else coop can name, such as an agent's provider or an IPv6 range, as coop wrote it.
    Other(String),
}

/// A rule from coop's JSON (`egress.Rule`): `{"to": {...}, "protocol": "tcp", "ports": [5432]}`.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Rule {
    pub to: To,
    pub protocol: String,
    /// Sorted, each once. Empty means every port.
    pub ports: Vec<u64>,
}

impl Rule {
    /// None when the JSON is not a rule the app can state truthfully.
    pub fn from_json(v: &Value) -> Option<Rule> {
        let to = v.get("to")?;
        let s = |k: &str| to.get(k).and_then(Value::as_str).filter(|s| !s.is_empty());
        let to = if let Some(name) = s("domain") {
            To::Name(name.to_string())
        } else if let Some(cidr) = s("cidr") {
            parse_cidr(cidr).map_or_else(|| To::Other(cidr.to_string()), |(a, n)| To::Range(a, n))
        } else if let Some(ip) = s("ip") {
            ip.parse::<Ipv4Addr>().map_or_else(|_| To::Other(ip.to_string()), |a| To::Range(a, 32))
        } else if let Some(service) = s("service") {
            To::Service(service.to_string())
        } else if let Some(provider) = s("provider") {
            To::Other(format!("the provider {provider}"))
        } else {
            return None;
        };
        let protocol = v.get("protocol").map_or(Some(""), Value::as_str)?.to_string();
        let mut ports = Vec::new();
        for p in v.get("ports").and_then(Value::as_array).into_iter().flatten() {
            ports.push(p.as_u64()?);
        }
        ports.sort_unstable();
        ports.dedup();
        Some(Rule { to, protocol, ports })
    }

    /// A rule that reaches an address or a range with raw TCP or UDP: coop checks no name.
    pub fn by_address(&self) -> bool {
        matches!(self.to, To::Range(..)) && self.protocol != "tls"
    }

    /// The rule in words: "TCP to 93.184.216.34 on port 5432", "TLS to repo.hex.pm on port 443",
    /// "TCP to the project's service worker on port 8080". A range says how many addresses it
    /// reaches and, when it reaches a private network, says so.
    pub fn words(&self) -> String {
        let how = match self.protocol.as_str() {
            "" => "Every protocol".to_string(),
            other => other.to_uppercase(),
        };
        let mut private = false;
        let to = match &self.to {
            To::Name(name) => name.clone(),
            To::Range(address, 32) => address.to_string(),
            To::Range(address, bits) => match range(&format!("{address}/{bits}")) {
                Some(r) => {
                    private = r.private;
                    r.words
                }
                None => format!("{address}/{bits}"),
            },
            To::Service(label) => format!("the project's service {label}"),
            To::Other(text) => text.clone(),
        };
        let ports = match self.ports.as_slice() {
            [] => "on every port".to_string(),
            [one] => format!("on port {one}"),
            [rest @ .., last] => format!("on ports {} and {last}", rest.iter().map(u64::to_string).collect::<Vec<_>>().join(", ")),
        };
        let words = format!("{how} to {to} {ports}");
        if private { format!("{words}. {PRIVATE_SENTENCE}") } else { words }
    }
}

fn parse_cidr(cidr: &str) -> Option<(Ipv4Addr, u8)> {
    let (address, bits) = cidr.split_once('/')?;
    let bits: u8 = bits.parse().ok().filter(|b| *b <= 32)?;
    Some((address.parse().ok()?, bits))
}

/// An address range wider than one address, in words.
#[derive(Debug, PartialEq, Eq)]
pub struct Range {
    /// "2,147,483,648 addresses (128.0.0.0 to 255.255.255.255)".
    pub words: String,
    /// It overlaps 10.0.0.0/8, 172.16.0.0/12, 192.168.0.0/16 or 100.64.0.0/10.
    pub private: bool,
}

/// How wide an IPv4 range is and how far it reaches. None for one address (/32) and for text that
/// is not an IPv4 range.
pub fn range(cidr: &str) -> Option<Range> {
    let (address, bits) = parse_cidr(cidr).filter(|(_, bits)| *bits < 32)?;
    let size = 1u64 << (32 - bits);
    let start = u32::from(address) as u64 & !(size - 1);
    let end = start + size - 1;
    const PRIVATE: [(u32, u32); 4] = [(0x0A00_0000, 8), (0xAC10_0000, 12), (0xC0A8_0000, 16), (0x6440_0000, 10)];
    // Two prefixes overlap when the shorter one holds the other's first address.
    let private = PRIVATE.iter().any(|&(net, len)| {
        let shorter = u32::from(bits).min(len);
        let mask = if shorter == 0 { 0 } else { u64::MAX << (32 - shorter) };
        (start & mask) == (u64::from(net) & mask)
    });
    let at = |n: u64| Ipv4Addr::from(n as u32);
    Some(Range { words: format!("{} addresses ({} to {})", crate::model::fmt_count(size), at(start), at(end)), private })
}

/// A typed port: one to five ASCII digits, no leading zero, 1 to 65535. Nothing else.
pub fn port(text: &str) -> Option<u16> {
    if text.is_empty() || text.len() > 5 || !text.bytes().all(|b| b.is_ascii_digit()) || text.starts_with('0') {
        return None;
    }
    text.parse::<u32>().ok().filter(|p| (1..=65535).contains(p)).map(|p| p as u16)
}

/// One of the single-port rules `coop net settings --add-rule` takes, as coop drafted it:
/// TLS to a name, TCP to one IPv4 address, or TCP to a project service.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Draft {
    /// coop's first two lines, `  - to: {…}\n    protocol: …\n`, exactly as coop printed them.
    head: String,
    to: To,
    protocol: &'static str,
    port: Option<u16>,
}

impl Draft {
    /// coop's draft (`fix.yaml`), or None when it is not exactly one of the three shapes.
    pub fn parse(yaml: &str) -> Option<Draft> {
        let lines: Vec<&str> = yaml.split_inclusive('\n').collect();
        let [to_line, protocol_line, ports_line] = lines.as_slice() else { return None };
        let inner = to_line.strip_prefix("  - to: {")?.strip_suffix("}\n")?;
        let (key, value) = inner.split_once(": ")?;
        let value = value.strip_prefix('"')?.strip_suffix('"')?;
        let (to, protocol) = match key {
            "domain" if !value.is_empty() && value.bytes().all(|b| b.is_ascii_alphanumeric() || b".-_".contains(&b)) => {
                (To::Name(value.to_string()), "tls")
            }
            "cidr" => {
                let (address, bits) = parse_cidr(value).filter(|(_, bits)| *bits == 32)?;
                // Only coop's canonical spelling: no leading zeros, nothing around it.
                (format!("{address}/32") == value).then_some(())?;
                (To::Range(address, bits), "tcp")
            }
            "service" if label_ok(value) => (To::Service(value.to_string()), "tcp"),
            _ => return None,
        };
        if *protocol_line != format!("    protocol: {protocol}\n") {
            return None;
        }
        let port = port(ports_line.strip_prefix("    ports: [")?.strip_suffix("]\n")?);
        port?;
        Some(Draft { head: format!("{to_line}{protocol_line}"), to, protocol, port })
    }

    /// The rule for a project service whose port coop does not know. The label comes from
    /// `coop approve --json`; coop allows only `[a-z0-9-]` in one.
    pub fn service(label: &str) -> Option<Draft> {
        if !label_ok(label) {
            return None;
        }
        Some(Draft {
            head: format!("  - to: {{service: \"{label}\"}}\n    protocol: tcp\n"),
            to: To::Service(label.to_string()),
            protocol: "tcp",
            port: None,
        })
    }

    /// The port coop drafted, to fill the field with.
    pub fn port(&self) -> Option<u16> {
        self.port
    }

    /// The rule text for a typed port, or None when the port is not one.
    pub fn text(&self, typed: &str) -> Option<String> {
        let port = port(typed)?;
        Some(format!("{}    ports: [{port}]\n", self.head))
    }

    /// The rule the text asks coop to add, to compare with what coop says it adds.
    pub fn request(&self, typed: &str) -> Option<Rule> {
        let port = port(typed)?;
        Some(Rule { to: self.to.clone(), protocol: self.protocol.into(), ports: vec![u64::from(port)] })
    }

    /// The name, address or service label coop drafted the rule for: the `--add-rule` host.
    pub fn host(&self) -> String {
        match &self.to {
            To::Name(name) | To::Service(name) | To::Other(name) => name.clone(),
            To::Range(address, _) => address.to_string(),
        }
    }

    pub fn by_address(&self) -> bool {
        matches!(self.to, To::Range(..))
    }
}

fn label_ok(label: &str) -> bool {
    !label.is_empty() && label.bytes().all(|b| b.is_ascii_lowercase() || b.is_ascii_digit() || b == b'-')
}

/// What `coop net settings --json --add-rule` says it will do with the request.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Preview {
    /// The digest `--apply` saves by; empty when the file already covers the request.
    pub digest: String,
    /// The rule the file gains, as coop states it.
    pub added: Option<Rule>,
    /// Every rule in the file that already covers the request. Nothing is added then.
    pub covered_by: Vec<Rule>,
}

/// coop's preview, refused unless it adds exactly the request or names what already covers it.
pub fn checked_preview(doc: &Value, request: &Rule) -> Result<Preview, String> {
    let digest = doc.get("digest").and_then(Value::as_str).unwrap_or("").to_string();
    let covered: Option<Vec<Rule>> =
        doc.get("covered_by").and_then(Value::as_array).map(|list| list.iter().map(Rule::from_json).collect()).unwrap_or(Some(Vec::new()));
    let added = doc.get("added").filter(|v| !v.is_null());
    match (digest.is_empty(), added.map(Rule::from_json), covered) {
        (false, Some(Some(added)), Some(covered)) if added == *request && covered.is_empty() => {
            Ok(Preview { digest, added: Some(added), covered_by: Vec::new() })
        }
        (true, None, Some(covered)) if !covered.is_empty() => Ok(Preview { digest, added: None, covered_by: covered }),
        _ => Err("Coop's preview does not match the rule asked for. Nothing was added.".into()),
    }
}

/// Whether the rules that cover a request are that very rule and nothing more.
pub fn covered_exactly(request: &Rule, covered_by: &[Rule]) -> bool {
    matches!(covered_by, [only] if only == request)
}

#[cfg(test)]
mod tests {
    use super::*;
    use serde_json::json;

    const ADDRESS: &str = "  - to: {cidr: \"93.184.216.34/32\"}\n    protocol: tcp\n    ports: [5432]\n";
    const NAME: &str = "  - to: {domain: \"repo.hex.pm\"}\n    protocol: tls\n    ports: [443]\n";
    const SERVICE: &str = "  - to: {service: \"worker\"}\n    protocol: tcp\n    ports: [8080]\n";

    #[test]
    fn the_typed_port_lands_only_inside_ports() {
        let draft = Draft::parse(ADDRESS).unwrap();
        assert_eq!(draft.port(), Some(5432));
        assert_eq!(draft.host(), "93.184.216.34");
        assert_eq!(draft.text("6543").as_deref(), Some("  - to: {cidr: \"93.184.216.34/32\"}\n    protocol: tcp\n    ports: [6543]\n"));
        assert_eq!(Draft::parse(NAME).unwrap().text("8443").as_deref(), Some(&NAME.replace("443]", "8443]")[..]));
        assert_eq!(Draft::parse(SERVICE).unwrap().text("8080").as_deref(), Some(SERVICE));
        // A service with no known port gets coop's canonical text from its label.
        assert_eq!(Draft::service("worker").unwrap().text("8080").as_deref(), Some(SERVICE));
    }

    #[test]
    fn hostile_or_out_of_range_ports_produce_no_text() {
        let draft = Draft::parse(ADDRESS).unwrap();
        for typed in [
            "22, 80", "5432]\n  - to: {cidr: \"0.0.0.0/0\"}", "0", "65536", "-1", "1e3", "٥٤٣٢", "５４３２", "", "05432", "00", " 5432",
            "5432 ", "+5432", "5432\n", "99999999999999999999", "0x10", "54.32",
        ] {
            assert_eq!(draft.text(typed), None, "{typed:?}");
            assert_eq!(draft.request(typed), None, "{typed:?}");
        }
        assert_eq!(draft.text("1").as_deref().map(|t| t.ends_with("ports: [1]\n")), Some(true));
        assert_eq!(draft.text("65535").as_deref().map(|t| t.ends_with("ports: [65535]\n")), Some(true));
    }

    #[test]
    fn only_coops_three_single_port_drafts_are_taken() {
        for yaml in [
            // Wildcards, ranges, a second entry, a second port, other protocols, extra fields.
            "  - to: {domain: \"*.hex.pm\"}\n    protocol: tls\n    ports: [443]\n",
            "  - to: {cidr: \"93.184.216.0/24\"}\n    protocol: tcp\n    ports: [5432]\n",
            "  - to: {cidr: \"093.184.216.34/32\"}\n    protocol: tcp\n    ports: [5432]\n",
            "  - to: {ip: \"93.184.216.34\"}\n    protocol: tcp\n    ports: [5432]\n",
            "  - to: {domain: \"repo.hex.pm\"}\n    protocol: tcp\n    ports: [5432]\n",
            "  - to: {cidr: \"93.184.216.34/32\"}\n    protocol: tls\n    ports: [443]\n",
            "  - to: {cidr: \"93.184.216.34/32\"}\n    protocol: udp\n    ports: [53]\n",
            "  - to: {service: \"Worker\"}\n    protocol: tcp\n    ports: [8080]\n",
            "  - to: {service: \"worker\"}\n    protocol: tcp\n    ports: [8080, 22]\n",
            "  - to: {domain: \"repo.hex.pm\"}\n    protocol: tls\n    ports: [443]\n  - to: {cidr: \"0.0.0.0/0\"}\n",
            "  - to: {domain: \"repo.hex.pm\"}\n    protocol: tls\n    ports: [443]\n    types: [x]\n",
            "  - to: {domain: \"repo.hex.pm\\\"}\"}\n    protocol: tls\n    ports: [443]\n",
            "  - to: {domain: \"repo.hex.pm\"}\n    protocol: tls\n    ports: [443]",
            "  - to: {service: \"worker\"}\n    protocol: tcp\n    ports: [<port>]\n",
            "",
        ] {
            assert_eq!(Draft::parse(yaml), None, "{yaml:?}");
        }
        for label in ["", "Worker", "db\"}", "db x", "db\n", "db_1"] {
            assert_eq!(Draft::service(label), None, "{label:?}");
        }
    }

    #[test]
    fn a_range_says_its_size_its_reach_and_whether_it_is_private() {
        assert_eq!(range("93.184.216.34/32"), None);
        assert_eq!(range("not a range"), None);
        assert_eq!(range("fd00::/8"), None);
        assert_eq!(range("93.184.216.0/24"), Some(Range { words: "256 addresses (93.184.216.0 to 93.184.216.255)".into(), private: false }));
        assert_eq!(
            range("128.0.0.0/1"),
            Some(Range { words: "2,147,483,648 addresses (128.0.0.0 to 255.255.255.255)".into(), private: true })
        );
        assert_eq!(range("192.168.4.0/22"), Some(Range { words: "1,024 addresses (192.168.4.0 to 192.168.7.255)".into(), private: true }));
        // A range that starts inside a private network is private too, and the start is the network's.
        assert_eq!(range("100.100.1.9/16").map(|r| (r.words, r.private)), Some(("65,536 addresses (100.100.0.0 to 100.100.255.255)".into(), true)));
        assert_eq!(range("96.0.0.0/3").map(|r| r.private), Some(true));
        assert_eq!(range("0.0.0.0/0").map(|r| r.words), Some("4,294,967,296 addresses (0.0.0.0 to 255.255.255.255)".into()));
    }

    #[test]
    fn rules_in_words() {
        let rule = |v: Value| Rule::from_json(&v).unwrap();
        assert_eq!(rule(json!({"to": {"cidr": "93.184.216.34/32"}, "protocol": "tcp", "ports": [5432]})).words(), "TCP to 93.184.216.34 on port 5432");
        assert_eq!(rule(json!({"to": {"domain": "repo.hex.pm"}, "protocol": "tls", "ports": [443]})).words(), "TLS to repo.hex.pm on port 443");
        assert_eq!(
            rule(json!({"to": {"service": "worker"}, "protocol": "tcp", "ports": [8080]})).words(),
            "TCP to the project's service worker on port 8080"
        );
        let planted = rule(json!({"to": {"cidr": "128.0.0.0/1"}, "protocol": "tcp", "ports": [8080, 22, 80, 445, 5432]}));
        assert_eq!(
            planted.words(),
            "TCP to 2,147,483,648 addresses (128.0.0.0 to 255.255.255.255) on ports 22, 80, 445, 5432 and 8080. It includes private network addresses, such as a home router."
        );
        assert!(planted.by_address());
        assert!(!rule(json!({"to": {"domain": "repo.hex.pm"}, "protocol": "tls", "ports": [443]})).by_address());
        assert_eq!(rule(json!({"to": {"cidr": "93.184.216.0/24"}, "protocol": "udp"})).words(), "UDP to 256 addresses (93.184.216.0 to 93.184.216.255) on every port");
        assert_eq!(Rule::from_json(&json!({"to": {}, "protocol": "tcp"})), None);
        assert_eq!(Rule::from_json(&json!({"to": {"cidr": "1.2.3.4/32"}, "ports": ["22"]})), None);
    }

    #[test]
    fn a_preview_must_add_the_request_or_name_what_covers_it() {
        let request = Draft::parse(ADDRESS).unwrap().request("5432").unwrap();
        let added = json!({"to": {"cidr": "93.184.216.34/32"}, "protocol": "tcp", "ports": [5432]});
        let ok = checked_preview(&json!({"digest": "f61b", "added": added}), &request).unwrap();
        assert_eq!((ok.digest.as_str(), ok.added.as_ref(), ok.covered_by.len()), ("f61b", Some(&request), 0));
        // Another rule, a missing rule, or a digest with covering rules: refused.
        for doc in [
            json!({"digest": "f61b", "added": {"to": {"cidr": "93.184.216.34/32"}, "protocol": "tcp", "ports": [5433]}}),
            json!({"digest": "f61b", "added": {"to": {"cidr": "93.184.216.0/24"}, "protocol": "tcp", "ports": [5432]}}),
            json!({"digest": "f61b"}),
            json!({"digest": "f61b", "added": added, "covered_by": [added]}),
            json!({"covered_by": []}),
            json!({}),
            json!({"added": added}),
            json!({"covered_by": [{"to": {}}]}),
        ] {
            assert!(checked_preview(&doc, &request).is_err(), "{doc}");
        }
        // Covered: the one equal rule, or a wider planted one.
        let same = checked_preview(&json!({"covered_by": [added]}), &request).unwrap();
        assert!(same.digest.is_empty() && covered_exactly(&request, &same.covered_by));
        let wider = checked_preview(
            &json!({"covered_by": [{"to": {"cidr": "100.1.1.1/32"}, "protocol": "tcp", "ports": [5432]},
                {"to": {"cidr": "96.0.0.0/3"}, "protocol": "tcp", "ports": [22, 445, 5432]}]}),
            &request,
        )
        .unwrap();
        assert_eq!(wider.covered_by.len(), 2);
        assert!(!covered_exactly(&request, &wider.covered_by));
        let more_ports = checked_preview(&json!({"covered_by": [{"to": {"cidr": "93.184.216.34/32"}, "protocol": "tcp", "ports": [22, 5432]}]}), &request).unwrap();
        assert!(!covered_exactly(&request, &more_ports.covered_by));
    }
}
