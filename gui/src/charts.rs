//! Charts drawn straight onto the GPU canvas. Each one is a pure function of
//! its data and the app clock, so they scroll and pulse with no stored state.
//! The shell repaints on a timer; a chart never asks for a frame itself.

use std::cell::Cell;
use std::rc::Rc;

use gpui::prelude::*;
use gpui::{
    Background, BorderStyle, Bounds, ContentMask, Div, Hsla, IntoElement, LineCap, LineJoin, Path, PathBuilder, PathStyle, Pixels, Point,
    StrokeOptions, Styled, Window, canvas, div, fill, linear_color_stop, linear_gradient, point, px, quad, size,
};

use crate::glyph::{Element, Glyph, Motion, elements, scaled, still_form, stretch, timing};
use crate::model::{Verdict, now};
use crate::theme::{self, alpha};

/// The window holds its motion: it is not the active window, or macOS asks to reduce motion.
/// Each frame sets it before anything is drawn (`Shell::still`); every drawing that moves with
/// the clock reads it and draws its still form.
static STILL: std::sync::atomic::AtomicBool = std::sync::atomic::AtomicBool::new(false);

/// The one rule for holding motion still, from whether the window is active and whether macOS
/// asks to reduce motion. `Shell::still` decides each frame by it.
pub fn holds_still(active: bool, reduce_motion: bool) -> bool {
    !active || reduce_motion
}

#[cfg(test)]
mod still_tests {
    /// Reduce Motion holds the active window still too, and an inactive window holds still
    /// whatever macOS asks: the spinner and the running bar move only in the active window
    /// with Reduce Motion off.
    #[test]
    fn motion_moves_only_in_the_active_window_without_reduce_motion() {
        assert!(super::holds_still(true, true));
        assert!(super::holds_still(false, true));
        assert!(super::holds_still(false, false));
        assert!(!super::holds_still(true, false));
    }
}

pub fn set_still(still: bool) {
    STILL.store(still, std::sync::atomic::Ordering::Relaxed);
}

/// Whether the window is the active one. A worker that polls something slow for what only the
/// screen shows (container figures, the list of network records) asks, and polls less often
/// behind another app.
static WINDOW_ACTIVE: std::sync::atomic::AtomicBool = std::sync::atomic::AtomicBool::new(true);

pub fn set_window_active(active: bool) {
    WINDOW_ACTIVE.store(active, std::sync::atomic::Ordering::Relaxed);
}

pub fn window_active() -> bool {
    WINDOW_ACTIVE.load(std::sync::atomic::Ordering::Relaxed)
}

static FIGURES_SHOWN: std::sync::atomic::AtomicBool = std::sync::atomic::AtomicBool::new(true);

/// Whether the open page shows what containers use (Overview, Network, Boxes).
pub fn set_figures_shown(shown: bool) {
    FIGURES_SHOWN.store(shown, std::sync::atomic::Ordering::Relaxed);
}

/// Whether someone can read container figures now: the window is in front on a page that has them.
pub fn figures_read() -> bool {
    window_active() && FIGURES_SHOWN.load(std::sync::atomic::Ordering::Relaxed)
}

pub fn still() -> bool {
    STILL.load(std::sync::atomic::Ordering::Relaxed)
}

/// When a working mark last drew a moving frame, as the bits of `now()`.
static MARK_MOVED: std::sync::atomic::AtomicU64 = std::sync::atomic::AtomicU64::new(0);

/// Whether a working mark moved in the last quarter second. The window's frame loop draws its
/// next frame at `MARK_FRAME` while one does: a mark that asked for every frame of the display
/// rebuilt the whole window 120 times a second for a 14-point icon.
pub fn marks_moving() -> bool {
    let at = f64::from_bits(MARK_MOVED.load(std::sync::atomic::Ordering::Relaxed));
    at > 0. && now() - at < 0.25
}

/// The time between two frames of a moving mark, in milliseconds: 30 a second.
pub const MARK_FRAME: u64 = 33;

/// A mark drew a moving frame. The first one after a rest wakes the frame loop.
pub(crate) fn mark_moved() {
    let rested = !marks_moving();
    MARK_MOVED.store(now().max(f64::MIN_POSITIVE).to_bits(), std::sync::atomic::Ordering::Relaxed);
    if rested {
        crate::changes::wake();
    }
}

fn pt(x: f32, y: f32) -> Point<Pixels> {
    point(px(x), px(y))
}

/// Tangents for a monotone cubic through the points: the curve is smooth and
/// never rises above a peak or dips below a valley that the data does not have.
fn tangents(p: &[(f32, f32)]) -> Vec<f32> {
    let n = p.len();
    let mut d = vec![0.0; n.saturating_sub(1)];
    for i in 0..n.saturating_sub(1) {
        let dx = (p[i + 1].0 - p[i].0).max(1e-3);
        d[i] = (p[i + 1].1 - p[i].1) / dx;
    }
    let mut m = vec![0.0; n];
    if n < 2 {
        return m;
    }
    m[0] = d[0];
    m[n - 1] = d[n - 2];
    for i in 1..n - 1 {
        m[i] = if d[i - 1] * d[i] <= 0.0 { 0.0 } else { 2.0 * d[i - 1] * d[i] / (d[i - 1] + d[i]) };
    }
    m
}

fn trace(b: &mut PathBuilder, p: &[(f32, f32)], start: bool) {
    if p.is_empty() {
        return;
    }
    if start {
        b.move_to(pt(p[0].0, p[0].1));
    } else {
        b.line_to(pt(p[0].0, p[0].1));
    }
    let m = tangents(p);
    for i in 0..p.len() - 1 {
        let dx = (p[i + 1].0 - p[i].0) / 3.0;
        b.cubic_bezier_to(pt(p[i + 1].0, p[i + 1].1), pt(p[i].0 + dx, p[i].1 + m[i] * dx), pt(p[i + 1].0 - dx, p[i + 1].1 - m[i + 1] * dx));
    }
}

fn stroke(p: &[(f32, f32)], width: f32) -> Option<Path> {
    if p.len() < 2 {
        return None;
    }
    let mut b = PathBuilder::stroke(px(width));
    trace(&mut b, p, true);
    b.build().ok()
}

fn area(p: &[(f32, f32)], base: f32) -> Option<Path> {
    if p.len() < 2 {
        return None;
    }
    let mut b = PathBuilder::fill();
    b.move_to(pt(p[0].0, base));
    trace(&mut b, p, false);
    b.line_to(pt(p[p.len() - 1].0, base));
    b.close();
    b.build().ok()
}

fn fade(color: Hsla, top: f32) -> Background {
    linear_gradient(180.0, linear_color_stop(alpha(color, top), 0.0), linear_color_stop(alpha(color, 0.0), 1.0))
}

fn dot(window: &mut Window, x: f32, y: f32, r: f32, color: Hsla) {
    // A dot placed between device pixels is rounded to them, and its size then changes from frame
    // to frame as it moves, which reads as flicker. It is placed on whole device pixels instead.
    let scale = window.scale_factor();
    let snap = |v: f32| (v * scale).round() / scale;
    let r = (r * scale).round() / scale;
    let (x, y) = (snap(x - r) + r, snap(y - r) + r);
    let b = Bounds { origin: pt(x - r, y - r), size: size(px(r * 2.0), px(r * 2.0)) };
    window.paint_quad(fill(b, color).corner_radii(px(r)));
}

fn ring(window: &mut Window, x: f32, y: f32, r: f32, width: f32, color: Hsla) {
    let b = Bounds { origin: pt(x - r, y - r), size: size(px(r * 2.0), px(r * 2.0)) };
    window.paint_quad(quad(b, px(r), gpui::transparent_black(), px(width), color, BorderStyle::default()));
}

/// The next round number at or above `v`, so an axis reads 1.5 MB/s and not 1.37.
pub fn nice_max(v: f32) -> f32 {
    if v <= 0.0 {
        return 1.0;
    }
    let pow = 10f32.powf(v.log10().floor());
    for k in [1.0, 1.5, 2.0, 3.0, 4.0, 5.0, 7.5, 10.0] {
        if v <= k * pow {
            return k * pow;
        }
    }
    10.0 * pow
}

/// A small trend line with a soft fill and a dot on its newest value.
pub fn sparkline(values: Vec<f32>, color: Hsla) -> impl IntoElement + Styled {
    canvas(
        |_, _, _| {},
        move |bounds, _, window, _| {
            let (x0, y0) = (f32::from(bounds.origin.x), f32::from(bounds.origin.y));
            let (w, h) = (f32::from(bounds.size.width), f32::from(bounds.size.height));
            if values.len() < 2 || w < 8.0 {
                window.paint_quad(fill(Bounds { origin: pt(x0, y0 + h - 1.0), size: size(px(w), px(1.0)) }, theme::rule()));
                return;
            }
            // These are counts and rates, so the baseline is zero and a flat
            // zero series is a line along the bottom.
            let max = values.iter().cloned().fold(0.0f32, f32::max);
            let low = values.iter().cloned().fold(f32::MAX, f32::min);
            let min = if low > max * 0.5 { low - (max - low).max(max * 0.1) } else { 0.0 };
            let span = (max - min).max(1e-6);
            let pad = 3.0;
            let step = (w - pad) / (values.len() - 1) as f32;
            let pts: Vec<(f32, f32)> = values
                .iter()
                .enumerate()
                .map(|(i, v)| (x0 + i as f32 * step, y0 + pad + (h - pad * 2.0) * (1.0 - (v - min) / span)))
                .collect();
            if let Some(p) = area(&pts, y0 + h) {
                window.paint_path(p, fade(color, 0.22));
            }
            if let Some(p) = stroke(&pts, 1.5) {
                window.paint_path(p, color);
            }
            let (lx, ly) = pts[pts.len() - 1];
            dot(window, lx, ly, 2.5, color);
        },
    )
}

/// Use over time from a zero baseline, with a dashed mark where something was refused. `marks` are
/// indexes into `values`.
pub fn use_line(values: Vec<f32>, marks: Vec<usize>, color: Hsla, mark: Hsla) -> impl IntoElement + Styled {
    canvas(
        |_, _, _| {},
        move |bounds, _, window, _| {
            let (x0, y0) = (f32::from(bounds.origin.x), f32::from(bounds.origin.y));
            let (w, h) = (f32::from(bounds.size.width), f32::from(bounds.size.height));
            let max = values.iter().cloned().fold(0.0f32, f32::max);
            if values.len() < 2 || w < 8.0 {
                return;
            }
            let step = w / (values.len() - 1) as f32;
            for at in &marks {
                let x = (x0 + *at as f32 * step).clamp(x0, x0 + w - 1.0);
                let mut y = y0;
                while y < y0 + h {
                    window.paint_quad(fill(Bounds { origin: pt(x, y), size: size(px(1.0), px(3.0f32.min(y0 + h - y))) }, mark));
                    y += 6.0;
                }
            }
            if max <= 0.0 {
                window.paint_quad(fill(Bounds { origin: pt(x0, y0 + h - 1.0), size: size(px(w), px(1.0)) }, theme::rule()));
                return;
            }
            let pts: Vec<(f32, f32)> =
                values.iter().enumerate().map(|(i, v)| (x0 + i as f32 * step, y0 + 2.0 + (h - 3.0) * (1.0 - v / max))).collect();
            if let Some(p) = area(&pts, y0 + h) {
                window.paint_path(p, fade(color, 0.16));
            }
            if let Some(p) = stroke(&pts, 1.5) {
                window.paint_path(p, color);
            }
        },
    )
}

/// A trend drawn faintly, to sit behind a figure without competing with it.
/// It rises from a zero baseline and has no dot, because the figure in front
/// is the value.
pub fn backdrop(values: Vec<f32>, color: Hsla) -> impl IntoElement + Styled {
    canvas(
        |_, _, _| {},
        move |bounds, _, window, _| {
            let (x0, y0) = (f32::from(bounds.origin.x), f32::from(bounds.origin.y));
            let (w, h) = (f32::from(bounds.size.width), f32::from(bounds.size.height));
            let max = values.iter().cloned().fold(0.0f32, f32::max);
            if values.len() < 2 || max <= 0.0 || w < 8.0 {
                return;
            }
            let step = w / (values.len() - 1) as f32;
            let pts: Vec<(f32, f32)> =
                values.iter().enumerate().map(|(i, v)| (x0 + i as f32 * step, y0 + 1.0 + (h - 2.0) * (1.0 - v / max))).collect();
            if let Some(p) = area(&pts, y0 + h) {
                window.paint_path(p, fade(color, 0.16));
            }
            if let Some(p) = stroke(&pts, 1.1) {
                window.paint_path(p, alpha(color, 0.34));
            }
        },
    )
}

/// One bar per value, the newest one in the accent color.
pub fn bars(values: Vec<u32>, color: Hsla, newest: Hsla) -> impl IntoElement + Styled {
    canvas(
        |_, _, _| {},
        move |bounds, _, window, _| {
            let (x0, y0) = (f32::from(bounds.origin.x), f32::from(bounds.origin.y));
            let (w, h) = (f32::from(bounds.size.width), f32::from(bounds.size.height));
            let n = values.len().max(1) as f32;
            let gap = 3.0;
            let bw = ((w - gap * (n - 1.0)) / n).max(1.0);
            let max = values.iter().cloned().max().unwrap_or(1).max(1) as f32;
            for (i, v) in values.iter().enumerate() {
                let bh = (h * *v as f32 / max).max(2.0);
                let b = Bounds { origin: pt(x0 + i as f32 * (bw + gap), y0 + h - bh), size: size(px(bw), px(bh)) };
                let c = if i + 1 == values.len() { newest } else { color };
                window.paint_quad(fill(b, c).corner_radii(px((bw / 2.0).min(2.0))));
            }
        },
    )
}

pub struct Line {
    pub pts: Vec<(f64, f32)>,
    pub color: Hsla,
    pub fill: f32,
}

/// A moment marked on a time chart with a dotted vertical line.
pub struct Mark {
    pub t: f64,
    /// The pointer is on it.
    pub hot: bool,
    /// What kind of moment it is: red for a blocked try, green for a secret or a server that was used.
    pub color: Hsla,
}

/// Seconds without a sample after which a held time chart steps on without one.
const QUIET: f64 = 4.0;

/// The time at a time chart's right edge, `end` for `time_chart`.
///
/// Moving, it sits `lag` behind the clock. `lag` must exceed the sampling interval, so the
/// newest stretch of line is always between two known samples and never jumps when the next one
/// arrives. Held still (`still()`), the edge sits on the newest sample instead, so the chart moves
/// when data arrives and not with the clock. With no sample for `QUIET` seconds it steps on in
/// whole `QUIET`s, so a series that stopped still shows its gap.
pub fn time_edge(newest: Option<f64>, lag: f64) -> f64 {
    edge_at(now(), newest, lag, still())
}

fn edge_at(clock: f64, newest: Option<f64>, lag: f64, held: bool) -> f64 {
    let edge = clock - lag;
    match newest {
        _ if !held => edge,
        Some(t) if edge - t < QUIET => t,
        _ => (edge / QUIET).floor() * QUIET,
    }
}

#[cfg(test)]
mod edge_tests {
    use super::edge_at;

    #[test]
    fn a_held_chart_moves_with_its_data_not_with_the_clock() {
        // Moving, the edge trails the clock.
        assert_eq!(edge_at(100.0, Some(99.0), 2.0, false), 98.0);
        assert_eq!(edge_at(100.5, Some(99.0), 2.0, false), 98.5);
        // Held, it sits on the newest sample while the clock runs on, and moves when one arrives.
        assert_eq!(edge_at(100.0, Some(99.0), 2.0, true), 99.0);
        assert_eq!(edge_at(102.5, Some(99.0), 2.0, true), 99.0);
        assert_eq!(edge_at(102.5, Some(101.0), 2.0, true), 101.0);
        // With samples stopped, it steps in whole QUIET seconds, never back past the last sample.
        assert_eq!(edge_at(110.0, Some(99.0), 2.0, true), 108.0);
        assert_eq!(edge_at(111.0, Some(99.0), 2.0, true), 108.0);
        assert_eq!(edge_at(110.0, None, 2.0, true), 108.0);
        assert!(edge_at(105.0, Some(99.0), 2.0, true) >= 99.0);
    }
}

/// Lines over `window_s` seconds up to `end` (`time_edge`), scrolling left as time passes.
///
/// `place` receives where the chart was drawn, so the page can tell which
/// mark the pointer is on.
pub fn time_chart(
    lines: Vec<Line>,
    marks: Vec<Mark>,
    window_s: f64,
    end: f64,
    max: f32,
    rules: usize,
    place: Rc<Cell<Bounds<Pixels>>>,
) -> impl IntoElement + Styled {
    canvas(
        move |bounds, _, _| place.set(bounds),
        move |bounds, _, window, _| {
            let (x0, y0) = (f32::from(bounds.origin.x), f32::from(bounds.origin.y));
            let (w, h) = (f32::from(bounds.size.width), f32::from(bounds.size.height));
            for i in 0..=rules {
                let y = y0 + (h - 1.0) * i as f32 / rules.max(1) as f32;
                let c = if i == rules { theme::white(0.10) } else { theme::white(0.045) }; // wash: a chart's baseline and its grid lines
                window.paint_quad(fill(Bounds { origin: pt(x0, y.round()), size: size(px(w), px(1.0)) }, c));
            }
            let start = end - window_s;
            let max = max.max(1e-3);
            window.with_content_mask(Some(ContentMask { bounds }), |window| {
                for line in &lines {
                    let first = line.pts.iter().rposition(|p| p.0 < start).unwrap_or(0);
                    let shown = &line.pts[first..];
                    // Where samples are missing the line stops and starts
                    // again. A line drawn across the gap would claim a steady
                    // rate nobody measured.
                    let mut steps: Vec<f64> = shown.windows(2).map(|p| p[1].0 - p[0].0).collect();
                    steps.sort_by(|a, b| a.total_cmp(b));
                    let usual = steps.get(steps.len() / 2).copied().unwrap_or(1.0);
                    let gap = (usual * 4.0).max(2.0);
                    let mut runs: Vec<Vec<(f32, f32)>> = vec![Vec::new()];
                    let mut last_t = f64::MIN;
                    for (t, v) in shown {
                        if last_t > f64::MIN && t - last_t > gap {
                            runs.push(Vec::new());
                        }
                        last_t = *t;
                        let x = x0 + ((t - start) / window_s) as f32 * w;
                        let y = y0 + (h - 2.0) * (1.0 - (v / max).clamp(0.0, 1.0)) + 1.0;
                        if let Some(run) = runs.last_mut() {
                            run.push((x, y));
                        }
                        if *t > end {
                            break;
                        }
                    }
                    // The newest run reaches the right edge while it is fresh.
                    if end - last_t < gap
                        && let Some(&(lx, ly)) = runs.last().and_then(|r| r.last())
                        && lx < x0 + w
                        && let Some(run) = runs.last_mut()
                    {
                        run.push((x0 + w + 1.0, ly));
                    }
                    for pts in &runs {
                        if line.fill > 0.0
                            && let Some(p) = area(pts, y0 + h)
                        {
                            window.paint_path(p, fade(line.color, line.fill));
                        }
                        if let Some(p) = stroke(pts, 1.6) {
                            window.paint_path(p, line.color);
                        }
                    }
                }
                for mark in &marks {
                    let x = x0 + ((mark.t - start) / window_s) as f32 * w;
                    if x < x0 || x > x0 + w {
                        continue;
                    }
                    let mut b =
                        if mark.hot { PathBuilder::stroke(px(1.5)) } else { PathBuilder::stroke(px(1.0)).dash_array(&[px(2.0), px(3.0)]) };
                    b.move_to(pt(x, y0 + 1.0));
                    b.line_to(pt(x, y0 + h - 1.0));
                    if let Ok(p) = b.build() {
                        window.paint_path(p, alpha(mark.color, if mark.hot { 1.0 } else { 0.7 }));
                    }
                    dot(window, x, y0 + 3.0, if mark.hot { 3.5 } else { 2.5 }, mark.color);
                }
            });
        },
    )
}

/// One connection path in the boundary diagram, in pixels from the canvas's
/// top-left corner.
pub struct FlowLink {
    pub y0: f32,
    pub y1: f32,
    /// 0..1, on a log scale of bytes per second, already eased over time.
    pub weight: f32,
    pub verdict: Verdict,
    /// App-clock time of the newest attempt, for the blocked pulse.
    pub seen: f64,
    pub phase: f32,
}

pub struct FlowGeometry {
    /// Where links leave the source cards.
    pub x_src: f32,
    /// The workspace boundary: the filter every connection crosses.
    pub x_edge: f32,
    /// Distance from the right edge to where links meet the destination cards.
    pub right_inset: f32,
}

fn cubic(p0: (f32, f32), c0: (f32, f32), c1: (f32, f32), p1: (f32, f32), t: f32) -> (f32, f32) {
    let u = 1.0 - t;
    let (a, b, c, d) = (u * u * u, 3.0 * u * u * t, 3.0 * u * t * t, t * t * t);
    (a * p0.0 + b * c0.0 + c * c1.0 + d * p1.0, a * p0.1 + b * c0.1 + c * c1.1 + d * p1.1)
}

/// The traffic between boxes and destinations. Allowed connections flow
/// through the boundary. A blocked one travels to the boundary and stops there.
pub fn flow(links: Vec<FlowLink>, g: FlowGeometry) -> impl IntoElement + Styled {
    canvas(
        |_, _, _| {},
        move |bounds, _, window, _| {
            // The shell already paces this page at 60 Hz while active.
            let (ox, oy) = (f32::from(bounds.origin.x), f32::from(bounds.origin.y));
            let w = f32::from(bounds.size.width);
            let (xs, xe, xd) = (ox + g.x_src, ox + g.x_edge, ox + w - g.right_inset);
            for l in &links {
                let (p0, p1) = ((xs, oy + l.y0), (xd, oy + l.y1));
                let bend = (xd - xs) * 0.5;
                let (c0, c1) = ((xs + bend, p0.1), (xd - bend, p1.1));
                // The point where this path meets the boundary.
                let mut te = 0.0;
                for i in 0..=40 {
                    te = i as f32 / 40.0;
                    if cubic(p0, c0, c1, p1, te).0 >= xe {
                        break;
                    }
                }
                let at_edge = cubic(p0, c0, c1, p1, te);
                match l.verdict {
                    Verdict::Blocked => {
                        let age = (now() - l.seen) as f32;
                        let hot = (1.0 - age / 2.4).clamp(0.0, 1.0);
                        let mut b = PathBuilder::stroke(px(1.0));
                        b.move_to(pt(p0.0, p0.1));
                        for i in 1..=12 {
                            let q = cubic(p0, c0, c1, p1, te * i as f32 / 12.0);
                            b.line_to(pt(q.0, q.1));
                        }
                        if let Ok(p) = b.build() {
                            window.paint_path(p, alpha(theme::danger(), 0.16 + 0.5 * hot));
                        }
                        let mut b = PathBuilder::stroke(px(1.0)).dash_array(&[px(2.0), px(5.0)]);
                        b.move_to(pt(at_edge.0 + 7.0, at_edge.1));
                        for i in 1..=14 {
                            let q = cubic(p0, c0, c1, p1, te + (1.0 - te) * i as f32 / 14.0);
                            b.line_to(pt(q.0, q.1));
                        }
                        if let Ok(p) = b.build() {
                            window.paint_path(p, theme::white(0.09)); // wash: a blocked try's dashed path on the network map
                        }
                        // A short bar across the path: the attempt ends here.
                        let bar = Bounds { origin: pt(at_edge.0 - 1.5, at_edge.1 - 5.0), size: size(px(3.0), px(10.0)) };
                        window.paint_quad(fill(bar, alpha(theme::danger(), 0.55 + 0.45 * hot)).corner_radii(px(1.5)));
                        if still() {
                            // The attempt's flight and its ring are motion; the bar says it all.
                        } else if age < 0.7 {
                            let s = (age / 0.7).clamp(0.0, 1.0);
                            let q = cubic(p0, c0, c1, p1, te * s);
                            dot(window, q.0, q.1, 2.4, theme::danger());
                        } else if age < 1.8 {
                            let s = (age - 0.7) / 1.1;
                            ring(window, at_edge.0, at_edge.1, 5.0 + 11.0 * s, 1.5, alpha(theme::danger(), 0.8 * (1.0 - s)));
                        }
                    }
                    _ => {
                        let wgt = l.weight.clamp(0.0, 1.0);
                        let mut b = PathBuilder::stroke(px(1.0 + 1.4 * wgt));
                        b.move_to(pt(p0.0, p0.1));
                        b.cubic_bezier_to(pt(p1.0, p1.1), pt(c0.0, c0.1), pt(c1.0, c1.1));
                        if let Ok(p) = b.build() {
                            window.paint_path(p, theme::white(0.07 + 0.09 * wgt)); // wash: a link on the network map, brighter as it carries more
                        }
                        // Every dot moves at one fixed speed, so a changing rate
                        // never moves a dot. A busier link lights more of its
                        // four dots, and each one fades in and out.
                        const DOTS: usize = 4;
                        let speed = 0.17 + 0.05 * l.phase as f64;
                        for k in 0..DOTS {
                            let lit =
                                if k == 0 { (wgt * 12.0).clamp(0.0, 1.0) } else { (wgt * DOTS as f32 - k as f32 + 0.5).clamp(0.0, 1.0) };
                            if lit <= 0.01 {
                                continue;
                            }
                            // Held still, each dot rests where the clock's start puts it.
                            let clock = if still() { 0.0 } else { now() * speed };
                            let s = (clock + (k as f64 / DOTS as f64) + l.phase as f64).fract() as f32;
                            let edge = (s / 0.07).min((1.0 - s) / 0.07).clamp(0.0, 1.0);
                            for (back, r, a) in [(0.0, 2.4, 0.95), (0.016, 1.8, 0.42), (0.032, 1.3, 0.18)] {
                                let q = cubic(p0, c0, c1, p1, (s - back).max(0.0));
                                dot(window, q.0, q.1, r, alpha(theme::success(), a * lit * edge));
                            }
                        }
                    }
                }
            }
        },
    )
}

/// Seconds in one direction. Out and back take the Tasks bar's 2.4-second beat.
const PULSE: f64 = 1.2;

/// A dot that breathes, for something that is working right now. Held still, its ring rests
/// at one size, so it still differs in shape from a plain dot.
pub fn pulse(color: Hsla) -> Div {
    use gpui::{Easing, TimedTransformation, Transformation};
    // Two masks on a 24-unit grid: the dot rests, and GPUI grows and fades the ring between
    // frames on its shared clock. The window is not built again for it, and every pulse in the
    // window breathes as one.
    const DOT: &[u8] = br#"<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24"><circle cx="12" cy="12" r="5"/></svg>"#;
    const RING: &[u8] =
        br#"<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24"><circle cx="12" cy="12" r="10.6" fill="none" stroke="black" stroke-width="2.4"/></svg>"#;
    let part = |mask: &'static [u8]| gpui::svg().data(mask).absolute().inset_0().size_full().text_color(color);
    let grown = |by: f32| Transformation::scale(size(by, by));
    let ring = if still() {
        part(RING).with_transformation(grown(0.78).with_alpha(0.22))
    } else {
        part(RING).with_timed_transformation(
            TimedTransformation::new(std::time::Duration::from_secs_f64(PULSE))
                .from(grown(0.6).with_alpha(0.65))
                .to(grown(1.).with_alpha(0.08))
                .alternate()
                .with_easing(Easing::EaseInOut)
                .with_max_fps(60.),
        )
    };
    div().relative().child(ring).child(part(DOT))
}

/// Work under way, drawn by the meaning's own motion (`Glyph::motion`) from its own picture, so
/// a view names the work and never draws a motion by hand. A meaning with no motion draws the
/// pulse. Held still (`still()`), it draws the motion's still form.
pub fn working(glyph: Glyph, size: f32, color: Hsla) -> Div {
    moving(glyph, size, color, None)
}

/// `working` held still or moving whatever the window says, for the icon sheet's side-by-side.
pub fn moving(glyph: Glyph, size: f32, color: Hsla, hold: Option<bool>) -> Div {
    let frame = div().size(px(size)).flex_none();
    let Some(motion) = glyph.motion() else { return frame.child(pulse(color).size_full()) };
    let held = move || hold.unwrap_or_else(still);
    if motion == Motion::Turn {
        // The mask turns as a whole: GPUI rotates the sprite, with no repaint of the window.
        use gpui::{TimedTransformation, Transformation};
        let mark = crate::pieces::icon(glyph, size, color);
        return frame.child(if held() {
            mark.with_transformation(Transformation::rotate(gpui::radians(std::f32::consts::PI)))
        } else {
            mark.with_timed_transformation(
                TimedTransformation::rotation(std::time::Duration::from_secs_f32(timing::TURN), Transformation::default()).with_max_fps(60.),
            )
        });
    }
    let parts = elements(glyph.moving());
    let still_parts = still_form(glyph);
    frame.child(
        canvas(
            |_, _, _| {},
            move |bounds, _, window, _| {
                let side = f32::from(bounds.size.width).min(f32::from(bounds.size.height));
                let (left, top) = (f32::from(bounds.center().x) - side / 2., f32::from(bounds.center().y) - side / 2.);
                let grid = Grid { left, top, unit: side / 24. };
                if held() {
                    for e in &still_parts {
                        grid.paint(window, e, color);
                    }
                    return;
                }
                window.with_content_mask(Some(ContentMask { bounds }), |window| paint_motion(window, &grid, motion, &parts, color));
                mark_moved();
            },
        )
        .size_full(),
    )
}

/// The 24-unit grid of a picture placed in its bounds.
struct Grid {
    left: f32,
    top: f32,
    unit: f32,
}

impl Grid {
    fn at(&self, (x, y): (f32, f32)) -> Point<Pixels> {
        pt(self.left + x * self.unit, self.top + y * self.unit)
    }

    /// One element as the mask draws it: stroke 1.75 units with round caps and joins, or filled.
    fn paint(&self, window: &mut Window, e: &Element, color: Hsla) {
        let color = if e.faint { alpha(color, 0.16) } else { color };
        for line in &e.lines {
            self.line(window, line, e.filled, color);
        }
    }

    fn line(&self, window: &mut Window, line: &[(f32, f32)], filled: bool, color: Hsla) {
        let Some(first) = line.first() else { return };
        let mut b = if filled {
            PathBuilder::fill()
        } else {
            PathBuilder::stroke(px(1.75 * self.unit)).with_style(PathStyle::Stroke(StrokeOptions {
                line_width: 1.75 * self.unit,
                line_cap: LineCap::Round,
                line_join: LineJoin::Round,
                ..Default::default()
            }))
        };
        b.move_to(self.at(*first));
        for p in &line[1..] {
            b.line_to(self.at(*p));
        }
        if filled {
            b.close();
        }
        // A single point is a dot: a stroke of no length draws nothing, so it is filled round.
        if !filled && line.iter().all(|p| p == first) {
            return dot(window, f32::from(self.at(*first).x), f32::from(self.at(*first).y), 0.875 * self.unit, color);
        }
        if let Ok(path) = b.build() {
            window.paint_path(path, color);
        }
    }
}

// Reduce the clock to one cycle before narrowing it. A week of uptime
// in f32 loses several frames between adjacent representable times.
fn phase(seconds: f64, period: f32) -> f32 {
    (seconds / f64::from(period)).fract() as f32
}

fn dot_light(beat: f32, dot: usize, count: usize) -> f32 {
    let distance = (beat - dot as f32).abs();
    let x = distance.min(count as f32 - distance).clamp(0., 1.);
    1. - 0.7 * x * x * (3. - 2. * x)
}

#[test]
fn agent_lights_crossfade_even_across_the_loop_boundary() {
    for frame in 0..108 {
        for dot in 0..3 {
            let light = |i: u32| dot_light((i % 108) as f32 / 36., dot, 3);
            assert!((light(frame + 1) - light(frame)).abs() < 0.04);
        }
    }
    assert!(dot_light(0., 0, 3) > 0.95 && dot_light(1., 0, 3) < 0.35);
}

#[test]
fn animation_clock_retains_frames_after_a_week() {
    let week = 7. * 86_400.;
    let elapsed = phase(week + 1. / 60., 1.5) - phase(week, 1.5);
    assert!((elapsed - 1. / 90.).abs() < 0.00001);
}

fn paint_motion(window: &mut Window, grid: &Grid, motion: Motion, parts: &[Element], color: Hsla) {
    let t = now();
    let rest = |i: usize, moved: &[usize]| !moved.contains(&i);
    match motion {
        Motion::Travel { parts: moved, way, .. } => {
            // One beat: the parts come from `way` behind, pass their resting place whole, and
            // leave `way` ahead as they fade.
            let beat = phase(t, timing::TRAVEL);
            let eased = beat * beat * (3. - 2. * beat);
            let d = -1. + 2. * eased;
            let fade = (1. - d.abs()).clamp(0., 1.);
            for (i, e) in parts.iter().enumerate() {
                if rest(i, moved) {
                    grid.paint(window, e, color);
                } else {
                    grid.paint(window, &moved_by(e, way.0 * d, way.1 * d), alpha(color, fade));
                }
            }
        }
        Motion::Flow { part } => {
            for (i, e) in parts.iter().enumerate() {
                grid.paint(window, e, if i == part { alpha(color, 0.28) } else { color });
            }
            // Let the tail clear the path just as the next pass begins.
            let tail = 0.55;
            let head = phase(t, timing::FLOW) * (1. + tail);
            for line in parts.get(part).map(|e| e.lines.as_slice()).unwrap_or_default() {
                for k in (1..=6).rev() {
                    let from = (head - tail * k as f32 / 6.).max(0.);
                    let strength = 1. / k as f32;
                    if head.min(1.) > from {
                        grid.line(window, &stretch(line, from, head.min(1.)), false, alpha(color, strength));
                    }
                }
            }
        }
        Motion::Draw { parts: drawn } => {
            // Drawn out from the point nearest the middle and back: whole at the beat's ends.
            let p = 0.5 + 0.5 * (phase(t, timing::BREATH) * std::f32::consts::TAU).cos();
            for (i, e) in parts.iter().enumerate() {
                if rest(i, drawn) {
                    grid.paint(window, e, color);
                    continue;
                }
                for line in &e.lines {
                    let c = middle_fraction(line);
                    grid.line(window, &stretch(line, c - p * c, c + p * (1. - c)), false, color);
                }
            }
        }
        Motion::Blink { parts: lit } => {
            let beat = phase(t, timing::BREATH) * lit.len() as f32;
            for (i, e) in parts.iter().enumerate() {
                let light = lit.iter().position(|l| *l == i).map_or(1., |k| dot_light(beat, k, lit.len()));
                grid.paint(window, e, alpha(color, light));
            }
        }
        Motion::Breathe { parts: grown } => {
            let k = 1.25 - 0.25 * (phase(t, timing::BREATH) * std::f32::consts::TAU).cos();
            for (i, e) in parts.iter().enumerate() {
                grid.paint(window, &if rest(i, grown) { e.clone() } else { scaled(e, k) }, color);
            }
        }
        Motion::Turn => {}
    }
}

fn moved_by(e: &Element, dx: f32, dy: f32) -> Element {
    crate::glyph::moved(e, dx, dy)
}

/// How far along a line its point nearest the picture's middle lies, as a fraction.
fn middle_fraction(line: &[(f32, f32)]) -> f32 {
    let d = |p: &(f32, f32)| (p.0 - 12.).powi(2) + (p.1 - 12.).powi(2);
    let near = line.iter().enumerate().min_by(|a, b| d(a.1).total_cmp(&d(b.1))).map(|(i, _)| i).unwrap_or(0);
    let len = |l: &[(f32, f32)]| l.windows(2).map(|w| ((w[1].0 - w[0].0).powi(2) + (w[1].1 - w[0].1).powi(2)).sqrt()).sum::<f32>();
    let total = len(line);
    if total > 0. { len(&line[..=near]) / total } else { 0. }
}

/// A ring filled clockwise from the top by `frac`, over a faint whole ring: how full something is.
pub fn gauge(frac: f32, color: Hsla) -> impl IntoElement + Styled {
    canvas(
        |_, _, _| {},
        move |bounds, _, window, _| {
            let c = bounds.center();
            let (cx, cy) = (f32::from(c.x), f32::from(c.y));
            let r = f32::from(bounds.size.width).min(f32::from(bounds.size.height)) / 2.0 - 1.0;
            ring(window, cx, cy, r + 0.9, 1.8, alpha(theme::muted(), 0.3));
            let frac = frac.clamp(0.0, 1.0);
            if frac <= 0.0 {
                return;
            }
            // The arc as short straight pieces: at this size they read as a curve.
            let steps = ((frac * 48.0).ceil() as usize).max(2);
            let at = |i: usize| {
                let a = -std::f32::consts::FRAC_PI_2 + std::f32::consts::TAU * frac * i as f32 / steps as f32;
                pt(cx + r * a.cos(), cy + r * a.sin())
            };
            let mut b = PathBuilder::stroke(px(1.8));
            b.move_to(at(0));
            for i in 1..=steps {
                b.line_to(at(i));
            }
            if let Ok(path) = b.build() {
                window.paint_path(path, color);
            }
        },
    )
}

/// One arrow from the end of a bar to the start of another, in the canvas's own coordinates.
pub struct Join {
    pub from: (f32, f32),
    pub to: (f32, f32),
    pub color: Hsla,
    pub width: f32,
}

/// A path through corner points with each corner rounded.
fn elbow(p: &[(f32, f32)], width: f32) -> Option<Path> {
    let mut b = PathBuilder::stroke(px(width));
    b.move_to(pt(p[0].0, p[0].1));
    for i in 1..p.len() {
        let (at, last) = (p[i], i == p.len() - 1);
        if last {
            b.line_to(pt(at.0, at.1));
            break;
        }
        let (before, after) = (p[i - 1], p[i + 1]);
        let toward = |a: (f32, f32), b: (f32, f32)| {
            let (dx, dy) = (b.0 - a.0, b.1 - a.1);
            let len = (dx * dx + dy * dy).sqrt().max(1e-3);
            let r = 5.0f32.min(len / 2.0);
            (a.0 + dx / len * r, a.1 + dy / len * r)
        };
        let (into, out) = (toward(at, before), toward(at, after));
        b.line_to(pt(into.0, into.1));
        b.cubic_bezier_to(pt(out.0, out.1), pt(at.0, at.1), pt(at.0, at.1));
    }
    b.build().ok()
}

/// The dependency arrows of a Gantt chart: out of the blocker's end, along the gutter between
/// rows when the next bar starts further left, and into the start of the task that waits.
pub fn joins(joins: Vec<Join>, row: f32) -> impl IntoElement + Styled {
    canvas(
        |_, _, _| {},
        move |bounds, _, window, _| {
            let (x0, y0) = (f32::from(bounds.origin.x), f32::from(bounds.origin.y));
            for j in &joins {
                // Out of the underside of the blocker's bar near its end, so the words beside the
                // bar stay clear; then down or up to the row of the task that waits.
                let side = (j.to.1 - j.from.1).signum();
                let (ax, ay, bx, by) = (x0 + j.from.0 - 9.0, y0 + j.from.1 + side * 7.0, x0 + j.to.0, y0 + j.to.1);
                let tip = bx - 6.0;
                let points = if tip - ax >= 10.0 {
                    vec![(ax, ay), (ax, by), (tip, by)]
                } else {
                    let gutter = y0 + j.from.1 + side * row / 2.0;
                    vec![(ax, ay), (ax, gutter), (tip - 11.0, gutter), (tip - 11.0, by), (tip, by)]
                };
                if let Some(p) = elbow(&points, j.width) {
                    window.paint_path(p, j.color);
                }
                let mut head = PathBuilder::fill();
                head.move_to(pt(bx, by));
                head.line_to(pt(tip - 1.0, by - 4.0));
                head.line_to(pt(tip - 1.0, by + 4.0));
                head.close();
                if let Ok(p) = head.build() {
                    window.paint_path(p, j.color);
                }
                dot(window, ax, ay, 2.5, j.color);
            }
        },
    )
}
