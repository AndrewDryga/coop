//! co:op's colors and type, from brand/DESIGN.md: near-black matte surfaces,
//! amber for the primary action, cyan for the workspace boundary and links,
//! and status colors that always come with a word.

use std::borrow::Cow;
use std::sync::{Arc, LazyLock};

use gpui::{AssetSource, FontFeatures, Hsla, SharedString, rgb};

pub const SANS: &str = "Inter";
pub const DISPLAY: &str = "Inter Display";
pub const MONO: &str = "Menlo";

fn hex(v: u32) -> Hsla {
    rgb(v).into()
}

pub fn bg() -> Hsla {
    hex(0x0E1014)
}
pub fn rail() -> Hsla {
    hex(0x0B0D11)
}
pub fn surface() -> Hsla {
    hex(0x15191F)
}
pub fn raised() -> Hsla {
    hex(0x1C222B)
}
pub fn inset() -> Hsla {
    hex(0x0A0C10)
}
pub fn text() -> Hsla {
    hex(0xECE7DE)
}
pub fn body() -> Hsla {
    hex(0xBEC5CE)
}
pub fn muted() -> Hsla {
    hex(0x9AA2AF)
}
pub fn amber() -> Hsla {
    hex(0xE6A95C)
}
pub fn amber_hover() -> Hsla {
    hex(0xF0B872)
}
pub fn cyan() -> Hsla {
    hex(0x62D3F0)
}
pub fn success() -> Hsla {
    hex(0x36E6A5)
}
pub fn warning() -> Hsla {
    hex(0xFCD34D)
}
pub fn danger() -> Hsla {
    hex(0xFDA4AF)
}
pub fn on_accent() -> Hsla {
    hex(0x0E1014)
}
/// The outline around each place two compared screenshots differ: a color no screenshot of
/// the app itself uses.
pub fn diff_mark() -> Hsla {
    hex(0xFF2E88)
}

/// White at a low alpha: the ring around a surface and the rules between rows.
pub fn white(alpha: f32) -> Hsla {
    Hsla { h: 0.0, s: 0.0, l: 1.0, a: alpha }
}
pub fn ring() -> Hsla {
    white(0.08)
}
pub fn rule() -> Hsla {
    white(0.06)
}

pub fn alpha(c: Hsla, a: f32) -> Hsla {
    Hsla { a, ..c }
}

/// Figures that keep their width, so a changing number does not shift its row.
pub fn tnum() -> FontFeatures {
    static F: LazyLock<FontFeatures> = LazyLock::new(|| FontFeatures(Arc::new(vec![("tnum".to_string(), 1)])));
    F.clone()
}

/// The mark of the company behind an agent, as the co:op site draws it. An
/// agent the window cannot name has no mark.
pub fn mark(agent: &str) -> Option<&'static str> {
    match agent.to_lowercase().as_str() {
        "claude" => Some("marks/claude.svg"),
        "codex" | "openai" => Some("marks/openai.svg"),
        "grok" => Some("marks/grok.svg"),
        "antigravity" | "gemini" => Some("marks/antigravity.svg"),
        _ => None,
    }
}

pub struct Assets;

macro_rules! icon {
    ($body:expr) => {
        concat!(
            r##"<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24" fill="none" stroke="#000" stroke-width="1.75" stroke-linecap="round" stroke-linejoin="round">"##,
            $body,
            "</svg>"
        )
    };
}

fn icon_svg(name: &str) -> Option<&'static str> {
    // Lucide (lucide.dev, ISC licence): one consistent set, drawn on a 24-unit grid.
    Some(match name {
        "overview" => icon!(
            r#"<rect width="7" height="9" x="3" y="3" rx="1"/> <rect width="7" height="5" x="14" y="3" rx="1"/> <rect width="7" height="9" x="14" y="12" rx="1"/> <rect width="7" height="5" x="3" y="16" rx="1"/>"#
        ),
        "inbox" => icon!(
            r#"<polyline points="22 12 16 12 14 15 10 15 8 12 2 12"/> <path d="M5.45 5.11 2 12v6a2 2 0 0 0 2 2h16a2 2 0 0 0 2-2v-6l-3.45-6.89A2 2 0 0 0 16.76 4H7.24a2 2 0 0 0-1.79 1.11z"/>"#
        ),
        "tasks" => icon!(r#"<rect width="18" height="18" x="3" y="3" rx="2"/> <path d="M8 7v7"/> <path d="M12 7v4"/> <path d="M16 7v9"/>"#),
        "diff" => icon!(
            r#"<circle cx="5" cy="6" r="3"/> <path d="M12 6h5a2 2 0 0 1 2 2v7"/> <path d="m15 9-3-3 3-3"/> <circle cx="19" cy="18" r="3"/> <path d="M12 18H7a2 2 0 0 1-2-2V9"/> <path d="m9 15 3 3-3 3"/>"#
        ),
        "network" => icon!(
            r#"<rect x="16" y="16" width="6" height="6" rx="1"/> <rect x="2" y="16" width="6" height="6" rx="1"/> <rect x="9" y="2" width="6" height="6" rx="1"/> <path d="M5 16v-3a1 1 0 0 1 1-1h12a1 1 0 0 1 1 1v3"/> <path d="M12 12V8"/>"#
        ),
        "boxes" => icon!(
            r#"<path d="M2.97 12.92A2 2 0 0 0 2 14.63v3.24a2 2 0 0 0 .97 1.71l3 1.8a2 2 0 0 0 2.06 0L12 19v-5.5l-5-3-4.03 2.42Z"/> <path d="m7 16.5-4.74-2.85"/> <path d="m7 16.5 5-3"/> <path d="M7 16.5v5.17"/> <path d="M12 13.5V19l3.97 2.38a2 2 0 0 0 2.06 0l3-1.8a2 2 0 0 0 .97-1.71v-3.24a2 2 0 0 0-.97-1.71L17 10.5l-5 3Z"/> <path d="m17 16.5-5-3"/> <path d="m17 16.5 4.74-2.85"/> <path d="M17 16.5v5.17"/> <path d="M7.97 4.42A2 2 0 0 0 7 6.13v4.37l5 3 5-3V6.13a2 2 0 0 0-.97-1.71l-3-1.8a2 2 0 0 0-2.06 0l-3 1.8Z"/> <path d="M12 8 7.26 5.15"/> <path d="m12 8 4.74-2.85"/> <path d="M12 13.5V8"/>"#
        ),
        "accounts" => icon!(r#"<path d="M18 20a6 6 0 0 0-12 0"/> <circle cx="12" cy="10" r="4"/> <circle cx="12" cy="12" r="10"/>"#),
        "check" => icon!(r#"<path d="M20 6 9 17l-5-5"/>"#),
        "alert" => icon!(
            r#"<path d="m21.73 18-8-14a2 2 0 0 0-3.48 0l-8 14A2 2 0 0 0 4 21h16a2 2 0 0 0 1.73-3"/> <path d="M12 9v4"/> <path d="M12 17h.01"/>"#
        ),
        "pull-request" => icon!(
            r#"<circle cx="6" cy="6" r="3"/> <circle cx="6" cy="18" r="3"/> <circle cx="18" cy="18" r="3"/> <path d="M6 9v6m12 0V8a2 2 0 0 0-2-2h-4m3-3-3 3 3 3"/>"#
        ),
        "pull-request-closed" => icon!(
            r#"<circle cx="6" cy="6" r="3"/> <circle cx="6" cy="18" r="3"/> <circle cx="18" cy="18" r="3"/> <path d="M6 9v6m12 0v-3m-3-9 6 6m0-6-6 6"/>"#
        ),
        "branch" => icon!(
            r#"<line x1="6" x2="6" y1="3" y2="15"/> <circle cx="18" cy="6" r="3"/> <circle cx="6" cy="18" r="3"/> <path d="M18 9a9 9 0 0 1-9 9"/>"#
        ),
        "key" => icon!(
            r#"<path d="M2.586 17.414A2 2 0 0 0 2 18.828V21a1 1 0 0 0 1 1h3a1 1 0 0 0 1-1v-1a1 1 0 0 1 1-1h1a1 1 0 0 0 1-1v-1a1 1 0 0 1 1-1h.172a2 2 0 0 0 1.414-.586l.814-.814a6.5 6.5 0 1 0-4-4z"/> <circle cx="16.5" cy="7.5" r=".5" fill="currentColor"/>"#
        ),
        "ban" => icon!(r#"<circle cx="12" cy="12" r="10"/> <path d="m4.9 4.9 14.2 14.2"/>"#),
        "commit" => {
            icon!(r#"<circle cx="12" cy="12" r="3"/> <line x1="3" x2="9" y1="12" y2="12"/> <line x1="15" x2="21" y1="12" y2="12"/>"#)
        }
        "gauge" => icon!(r#"<path d="m12 14 4-4"/> <path d="M3.34 19a10 10 0 1 1 17.32 0"/>"#),
        "question" => icon!(r#"<circle cx="12" cy="12" r="10"/> <path d="M9.09 9a3 3 0 0 1 5.83 1c0 2-3 3-3 3"/> <path d="M12 17h.01"/>"#),
        "arrow" => icon!(r#"<path d="M5 12h14"/> <path d="m12 5 7 7-7 7"/>"#),
        "flame" => icon!(
            r#"<path d="M8.5 14.5A2.5 2.5 0 0 0 11 12c0-1.38-.5-2-1-3-1.072-2.143-.224-4.054 2-6 .5 2.5 2 4.9 4 6.5 2 1.6 3 3.5 3 5.5a7 7 0 1 1-14 0c0-1.153.433-2.294 1-3a2.5 2.5 0 0 0 2.5 2.5z"/>"#
        ),
        "arrow-left" => icon!(r#"<path d="M19 12H5"/> <path d="m12 19-7-7 7-7"/>"#),
        "undo" => icon!(r#"<path d="m9 4-6 6 6 6M3 10h12a5 5 0 0 1 0 10h-3"/>"#),
        "plus" => icon!(r#"<path d="M5 12h14"/> <path d="M12 5v14"/>"#),
        "comment" => icon!(r#"<path d="M21 15a2 2 0 0 1-2 2H7l-4 4V5a2 2 0 0 1 2-2h14a2 2 0 0 1 2 2z"/>"#),
        "minus" => icon!(r#"<path d="M5 12h14"/>"#),
        "wrap" => icon!(r#"<path d="M3 6h18"/> <path d="M3 12h15a3 3 0 1 1 0 6h-4"/> <path d="m16 16-2 2 2 2"/> <path d="M3 18h7"/>"#),
        "sidebar" => icon!(r#"<rect width="18" height="18" x="3" y="3" rx="2"/> <path d="M9 3v18"/>"#),
        "columns" => icon!(r#"<rect width="18" height="18" x="3" y="3" rx="2"/> <path d="M12 3v18"/>"#),
        "x" => icon!(r#"<path d="M18 6 6 18"/> <path d="m6 6 12 12"/>"#),
        "maximize" => icon!(r#"<path d="M15 3h6v6"/> <path d="m21 3-7 7"/> <path d="m3 21 7-7"/> <path d="M9 21H3v-6"/>"#),
        "minimize" => icon!(r#"<path d="m14 10 7-7"/> <path d="M20 10h-6V4"/> <path d="m3 21 7-7"/> <path d="M4 14h6v6"/>"#),
        "power" => icon!(r#"<path d="M12 2v10"/> <path d="M18.4 6.6a9 9 0 1 1-12.77.04"/>"#),
        "copy" => icon!(
            r#"<rect width="14" height="14" x="8" y="8" rx="2" ry="2"/> <path d="M4 16c-1.1 0-2-.9-2-2V4c0-1.1.9-2 2-2h10c1.1 0 2 .9 2 2"/>"#
        ),
        "terminal" => icon!(r#"<path d="m7 11 2-2-2-2"/> <path d="M11 13h4"/> <rect width="18" height="18" x="3" y="3" rx="2" ry="2"/>"#),
        "clock" => icon!(r#"<circle cx="12" cy="12" r="10"/> <polyline points="12 6 12 12 16 14"/>"#),
        "loop" => icon!(
            r#"<path d="m2 9 3-3 3 3"/> <path d="M13 18H7a2 2 0 0 1-2-2V6"/> <path d="m22 15-3 3-3-3"/> <path d="M11 6h6a2 2 0 0 1 2 2v10"/>"#
        ),
        "editor" => icon!(r#"<polyline points="16 18 22 12 16 6"/> <polyline points="8 6 2 12 8 18"/>"#),
        "lock" => icon!(r#"<rect width="18" height="11" x="3" y="11" rx="2" ry="2"/> <path d="M7 11V7a5 5 0 0 1 10 0v4"/>"#),
        "down" => icon!(r#"<path d="M12 5v14"/> <path d="m19 12-7 7-7-7"/>"#),
        "up" => icon!(r#"<path d="m5 12 7-7 7 7"/> <path d="M12 19V5"/>"#),
        "bulb" => icon!(
            r#"<path d="M15 14c.2-1 .7-1.7 1.5-2.5 1-.9 1.5-2.2 1.5-3.5A6 6 0 0 0 6 8c0 1 .2 2.2 1.5 3.5.7.7 1.3 1.5 1.5 2.5"/> <path d="M9 18h6"/> <path d="M10 22h4"/>"#
        ),
        "search" => icon!(r#"<circle cx="11" cy="11" r="8"/> <path d="m21 21-4.3-4.3"/>"#),
        "left" => icon!(r#"<path d="m15 18-6-6 6-6"/>"#),
        "chevron-down" => icon!(r#"<path d="m6 9 6 6 6-6"/>"#),
        "chevron-up" => icon!(r#"<path d="m18 15-6-6-6 6"/>"#),
        "chevrons-up" => icon!(r#"<path d="m17 11-5-5-5 5"/> <path d="m17 18-5-5-5 5"/>"#),
        "chevrons-down" => icon!(r#"<path d="m7 6 5 5 5-5"/> <path d="m7 13 5 5 5-5"/>"#),
        "sliders" => icon!(
            r#"<path d="M21 4h-7"/> <path d="M10 4H3"/> <path d="M21 12h-9"/> <path d="M8 12H3"/> <path d="M21 20h-5"/> <path d="M12 20H3"/> <path d="M14 2v4"/> <path d="M8 10v4"/> <path d="M16 18v4"/>"#
        ),
        "right" => icon!(r#"<path d="m9 18 6-6-6-6"/>"#),
        "paperclip" => icon!(
            r#"<path d="M13.234 20.252 21 12.3"/> <path d="m16 6-8.414 8.586a2 2 0 0 0 0 2.828 2 2 0 0 0 2.828 0l8.414-8.586a4 4 0 0 0 0-5.656 4 4 0 0 0-5.656 0l-8.415 8.585a6 6 0 1 0 8.486 8.486"/>"#
        ),
        "image" => icon!(
            r#"<rect width="18" height="18" x="3" y="3" rx="2" ry="2"/> <circle cx="9" cy="9" r="2"/> <path d="m21 15-3.086-3.086a2 2 0 0 0-2.828 0L6 21"/>"#
        ),
        "file" => icon!(r#"<path d="M15 2H6a2 2 0 0 0-2 2v16a2 2 0 0 0 2 2h12a2 2 0 0 0 2-2V7Z"/> <path d="M14 2v4a2 2 0 0 0 2 2h4"/>"#),
        "eye" => icon!(
            r#"<path d="M2.062 12.348a1 1 0 0 1 0-.696 10.75 10.75 0 0 1 19.876 0 1 1 0 0 1 0 .696 10.75 10.75 0 0 1-19.876 0"/> <circle cx="12" cy="12" r="3"/>"#
        ),
        "bolt" => icon!(
            r#"<path d="M4 14a1 1 0 0 1-.78-1.63l9.9-10.2a.5.5 0 0 1 .86.46l-1.92 6.02A1 1 0 0 0 13 10h7a1 1 0 0 1 .78 1.63l-9.9 10.2a.5.5 0 0 1-.86-.46l1.92-6.02A1 1 0 0 0 11 14z"/>"#
        ),
        "layers" => icon!(
            r#"<path d="M12.83 2.18a2 2 0 0 0-1.66 0L2.6 6.08a1 1 0 0 0 0 1.83l8.58 3.91a2 2 0 0 0 1.66 0l8.58-3.9a1 1 0 0 0 0-1.83z"/> <path d="M2 12a1 1 0 0 0 .58.91l8.6 3.91a2 2 0 0 0 1.65 0l8.58-3.9A1 1 0 0 0 22 12"/> <path d="M2 17a1 1 0 0 0 .58.91l8.6 3.91a2 2 0 0 0 1.65 0l8.58-3.9A1 1 0 0 0 22 17"/>"#
        ),
        "chip" => icon!(
            r#"<rect width="16" height="16" x="4" y="4" rx="2"/> <rect width="6" height="6" x="9" y="9" rx="1"/> <path d="M15 2v2"/> <path d="M15 20v2"/> <path d="M2 15h2"/> <path d="M2 9h2"/> <path d="M20 15h2"/> <path d="M20 9h2"/> <path d="M9 2v2"/> <path d="M9 20v2"/>"#
        ),
        "folder" => icon!(
            r#"<path d="M20 20a2 2 0 0 0 2-2V8a2 2 0 0 0-2-2h-7.9a2 2 0 0 1-1.69-.9L9.6 3.9A2 2 0 0 0 7.93 3H4a2 2 0 0 0-2 2v13a2 2 0 0 0 2 2Z"/>"#
        ),
        "pencil" => icon!(
            r#"<path d="M12 20h9"/> <path d="M16.376 3.622a1 1 0 0 1 3.002 3.002L7.368 18.635a2 2 0 0 1-.855.506l-2.872.838a.5.5 0 0 1-.62-.62l.838-2.872a2 2 0 0 1 .506-.854z"/> <path d="m15 5 3 3"/>"#
        ),
        "external" => {
            icon!(r#"<path d="M15 3h6v6"/> <path d="M10 14 21 3"/> <path d="M18 13v6a2 2 0 0 1-2 2H5a2 2 0 0 1-2-2V8a2 2 0 0 1 2-2h6"/>"#)
        }
        "ring" => icon!(r#"<circle cx="12" cy="12" r="10"/>"#),
        "spinner" => icon!(
            r#"<defs><linearGradient id="sweep"><stop stop-opacity="0"/><stop offset="1"/></linearGradient></defs>
               <circle cx="12" cy="12" r="10" stroke-opacity=".16"/>
               <path d="M2 12a10 10 0 0 1 20 0" stroke="url(#sweep)"/>"#
        ),
        "check-circle" => icon!(r#"<circle cx="12" cy="12" r="10"/> <path d="m9 12 2 2 4-4"/>"#),
        "x-circle" => icon!(r#"<circle cx="12" cy="12" r="10"/> <path d="m15 9-6 6"/> <path d="m9 9 6 6"/>"#),
        "box" => icon!(r#"<rect width="18" height="18" x="3" y="3" rx="2"/>"#),
        "box-check" => icon!(r#"<rect width="18" height="18" x="3" y="3" rx="2"/> <path d="m9 12 2 2 4-4"/>"#),
        "bot" => icon!(
            r#"<path d="M12 8V4H8"/> <rect width="16" height="12" x="4" y="8" rx="2"/> <path d="M2 14h2"/> <path d="M20 14h2"/> <path d="M15 13v2"/> <path d="M9 13v2"/>"#
        ),
        "merge" => icon!(r#"<circle cx="18" cy="18" r="3"/> <circle cx="6" cy="6" r="3"/> <path d="M6 21V9a9 9 0 0 0 9 9"/>"#),
        "shield" => icon!(
            r#"<path d="M20 13c0 5-3.5 7.5-7.66 8.95a1 1 0 0 1-.67-.01C7.5 20.5 4 18 4 13V6a1 1 0 0 1 1-1c2 0 4.5-1.2 6.24-2.72a1.17 1.17 0 0 1 1.52 0C14.51 3.81 17 5 19 5a1 1 0 0 1 1 1z"/> <path d="m9 12 2 2 4-4"/>"#
        ),
        "wand" => icon!(
            r#"<path d="m3 18 15-15a2.12 2.12 0 0 1 3 3L6 21a2.12 2.12 0 0 1-3-3ZM14 7l3 3M6 2v6M3 5h6M18 15v6M15 18h6M3 11h1M12 21v-1"/>"#
        ),
        "sparkles" => icon!(
            r#"<path d="M9.937 15.5A2 2 0 0 0 8.5 14.063l-6.135-1.582a.5.5 0 0 1 0-.962L8.5 9.936A2 2 0 0 0 9.937 8.5l1.582-6.135a.5.5 0 0 1 .963 0L14.063 8.5A2 2 0 0 0 15.5 9.937l6.135 1.581a.5.5 0 0 1 0 .964L15.5 14.063a2 2 0 0 0-1.437 1.437l-1.582 6.135a.5.5 0 0 1-.963 0z"/> <path d="M20 3v4"/> <path d="M22 5h-4"/> <path d="M4 17v2"/> <path d="M5 18H3"/>"#
        ),
        "play" => icon!(r#"<path d="M7 4.5v15l12-7.5z"/>"#),
        "pause" => icon!(r#"<path d="M8 5v14M16 5v14"/>"#),
        "dot" => icon!(r#"<circle cx="12" cy="12" r="2.4"/>"#),
        _ => return None,
    })
}

impl AssetSource for Assets {
    fn load(&self, path: &str) -> anyhow::Result<Option<Cow<'static, [u8]>>> {
        if let Some(name) = path.strip_prefix("icons/").and_then(|p| p.strip_suffix(".svg")) {
            return Ok(icon_svg(name).map(|s| Cow::Borrowed(s.as_bytes())));
        }
        Ok(match path {
            "marks/claude.svg" => Some(Cow::Borrowed(include_bytes!("../assets/marks/claude.svg").as_slice())),
            "marks/openai.svg" => Some(Cow::Borrowed(include_bytes!("../assets/marks/openai.svg").as_slice())),
            "marks/grok.svg" => Some(Cow::Borrowed(include_bytes!("../assets/marks/grok.svg").as_slice())),
            "marks/antigravity.svg" => Some(Cow::Borrowed(include_bytes!("../assets/marks/antigravity.svg").as_slice())),
            "coop-lockup.svg" => Some(Cow::Borrowed(include_bytes!("../assets/coop-lockup.svg").as_slice())),
            _ => None,
        })
    }

    fn list(&self, _path: &str) -> anyhow::Result<Vec<SharedString>> {
        Ok(Vec::new())
    }
}

pub fn fonts() -> Vec<Cow<'static, [u8]>> {
    vec![
        Cow::Borrowed(include_bytes!("../assets/fonts/Inter-Regular.ttf").as_slice()),
        Cow::Borrowed(include_bytes!("../assets/fonts/Inter-Medium.ttf").as_slice()),
        Cow::Borrowed(include_bytes!("../assets/fonts/Inter-SemiBold.ttf").as_slice()),
        Cow::Borrowed(include_bytes!("../assets/fonts/Inter-Bold.ttf").as_slice()),
        Cow::Borrowed(include_bytes!("../assets/fonts/InterDisplay-Medium.ttf").as_slice()),
        Cow::Borrowed(include_bytes!("../assets/fonts/InterDisplay-SemiBold.ttf").as_slice()),
        Cow::Borrowed(include_bytes!("../assets/fonts/InterDisplay-Bold.ttf").as_slice()),
    ]
}
