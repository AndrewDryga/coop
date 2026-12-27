//! The small subset of TeX we can draw natively. An unsupported equation stays verbatim.
#[derive(Clone, Debug, PartialEq)]
pub enum Expr {
    Text(String),
    Row(Vec<Expr>),
    Fraction(Box<Expr>, Box<Expr>),
    Root(Box<Expr>),
    Script(bool, Box<Expr>),
}

impl Expr {
    pub fn parse(src: &str) -> Option<Self> {
        if src.len() > 1024 {
            return None;
        }
        let mut rest = src.trim();
        let expr = Self::row(&mut rest, 0)?;
        rest.is_empty().then_some(expr)
    }

    fn row(rest: &mut &str, depth: usize) -> Option<Self> {
        let mut parts = Vec::new();
        while !rest.is_empty() && !rest.starts_with('}') {
            let next = Self::atom(rest, depth)?;
            if let (Some(Self::Text(prev)), Self::Text(t)) = (parts.last_mut(), &next) {
                prev.push_str(t);
            } else {
                parts.push(next);
            }
        }
        match parts.len() {
            0 => None,
            1 => parts.pop(),
            _ => Some(Self::Row(parts)),
        }
    }

    fn atom(rest: &mut &str, depth: usize) -> Option<Self> {
        if depth > 12 {
            return None;
        }
        let c = rest.chars().next()?;
        *rest = &rest[c.len_utf8()..];
        Some(match c {
            '{' => {
                let group = Self::row(rest, depth + 1)?;
                *rest = rest.strip_prefix('}')?;
                group
            }
            '^' | '_' => Self::Script(c == '^', Box::new(Self::atom(rest, depth + 1)?)),
            '\\' => {
                let n = rest.bytes().take_while(u8::is_ascii_alphabetic).count();
                let cmd = &rest[..n];
                *rest = rest[n..].trim_start();
                if cmd == "sqrt" && rest.starts_with('[') {
                    return None;
                }
                let mut arg = || {
                    *rest = rest.trim_start();
                    Self::atom(rest, depth + 1).map(Box::new)
                };
                match cmd {
                    "frac" | "dfrac" | "tfrac" => Self::Fraction(arg()?, arg()?),
                    "sqrt" => Self::Root(arg()?),
                    _ => Self::Text(symbol(cmd)?.to_owned()),
                }
            }
            '$' | '}' | '&' | '%' | '#' => return None,
            '-' => Self::Text("−".into()),
            '\n' => Self::Text(" ".into()),
            _ => Self::Text(c.into()),
        })
    }

    /// Inline equations stay part of their selectable paragraph.
    pub fn inline(&self) -> Option<String> {
        Some(match self {
            Self::Text(s) => s.clone(),
            Self::Row(row) => row.iter().map(Self::inline).collect::<Option<String>>()?,
            Self::Root(x) => format!("√({})", x.inline()?),
            Self::Fraction(a, b) => format!("({})/({})", a.inline()?, b.inline()?),
            Self::Script(up, x) => {
                let digits = if *up {
                    "⁰¹²³⁴⁵⁶⁷⁸⁹⁺⁻⁼⁽⁾ⁿⁱ"
                } else {
                    "₀₁₂₃₄₅₆₇₈₉₊₋₌₍₎ₙᵢ"
                };
                x.inline()?
                    .chars()
                    .map(|c| digits.chars().nth("0123456789+−=()ni".chars().position(|k| k == c)?))
                    .collect::<Option<String>>()?
            }
        })
    }
}

fn symbol(cmd: &str) -> Option<&'static str> {
    Some(match cmd {
        "alpha" => "α",
        "beta" => "β",
        "gamma" => "γ",
        "delta" => "δ",
        "epsilon" => "ε",
        "theta" => "θ",
        "lambda" => "λ",
        "mu" => "μ",
        "pi" => "π",
        "rho" => "ρ",
        "sigma" => "σ",
        "phi" => "φ",
        "omega" => "ω",
        "Delta" => "Δ",
        "Sigma" => "Σ",
        "Omega" => "Ω",
        "pm" => "±",
        "times" => "×",
        "div" => "÷",
        "cdot" => "·",
        "approx" => "≈",
        // TeX relation operators in the author's equation, independent of UI counts.
        "le" | "leq" => "\u{2264}",
        "ge" | "geq" => "\u{2265}",
        "ne" | "neq" => "≠",
        "to" => "→",
        "infty" => "∞",
        "int" => "∫",
        "sum" => "∑",
        "prod" => "∏",
        "partial" => "∂",
        "nabla" => "∇",
        "sin" => "sin",
        "cos" => "cos",
        "tan" => "tan",
        "log" => "log",
        "ln" => "ln",
        "lim" => "lim",
        _ => return None,
    })
}

pub fn display(first: &str, lines: &[&str]) -> Option<(String, usize)> {
    let rest = first.strip_prefix("$$")?;
    if let Some(one) = rest.strip_suffix("$$") {
        return Some((one.trim().into(), 0));
    }
    if !rest.trim().is_empty() {
        return None;
    }
    let mut len = 0;
    for (i, line) in lines.iter().enumerate() {
        if line.trim() == "$$" {
            return Some((lines[..i].join("\n"), i + 1));
        }
        len += line.len() + 1;
        if len > 1024 {
            break;
        }
    }
    None
}
