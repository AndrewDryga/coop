//! The screenshot viewer: one picture, or two that zoom and move together, side by side or under
//! a divider that slides across them. Each place where they differ is outlined and numbered, the
//! rest is dimmed, and the arrows up and down go from one change to the next.

use std::cell::{Cell, RefCell};
use std::collections::HashMap;
use std::path::PathBuf;

use gpui::Focusable;
use gpui::{Context, Div, FontWeight, MouseButton, Window, div, prelude::*, px, uniform_list};

use crate::model::*;
use crate::theme::{self, alpha};
use crate::ui::*;

/// The open viewer.
pub struct Lightbox {
    pub shots: Vec<String>,
    /// The person chose these pictures themselves, so they are shown at any size. Pictures a box
    /// wrote or an agent named are held to `picture::check`.
    pub own: bool,
    /// The picture shown, and in a comparison the left one.
    pub at: usize,
    /// The right picture of a comparison.
    pub other: Option<usize>,
    /// 1.0 fits the picture to its pane.
    pub zoom: f32,
    /// How far the picture is moved from the pane's center, in points.
    pub pan: (f32, f32),
    /// A drag in progress: where the pointer went down, and the pan then.
    pub drag: Option<((f32, f32), (f32, f32))>,
    /// The comparison waits for the person to pick its second picture: no file is named as this
    /// one's before or after, and taking the next file would compare pictures of different things.
    pub picking: bool,
    /// Each picture's change time when the picker was opened, so a picker tile shows the
    /// thumbnail made for the picture as it was then.
    pub picked: HashMap<String, Option<std::time::SystemTime>>,
    /// Whether differences are marked.
    pub marks: bool,
    pub diff: Option<Diff>,
    /// The two pictures share one pane, the older left of a divider and the newer right of it.
    pub swipe: bool,
    /// Where the divider stands, as a share of the pane's width.
    pub split: f32,
    /// The divider is being dragged.
    pub sliding: bool,
    /// The change the view last went to.
    pub change: Option<usize>,
    /// The change box under the pointer. It and the current change are the only boxes that show
    /// their number: numbers on every box pile up where changes are close.
    pub hovered: Option<usize>,
    /// How many comments on these pictures were added to a message since the viewer opened.
    pub notes: usize,
    /// Whose pictures these are: a fork (true) or a task, its project, and its name or id.
    /// A comment on a picture goes to that conversation.
    pub about: Option<(bool, String, String)>,
    /// The task the pictures are of when a comment goes to the project's agent, which the comment
    /// names: the Screens view's.
    pub task: Option<String>,
    /// A drag draws a box to comment on, not a move of the picture.
    pub noting: bool,
    /// The box was put there by Return and the arrows still move it: the comment field has not
    /// taken the keyboard yet.
    pub keyed: bool,
    /// Where the box being drawn started, in the picture's pixels.
    pub boxing: Option<(f32, f32)>,
    /// How far right of the first pane the box is being drawn.
    pub box_shift: f32,
    /// The box drawn: two corners in the picture's pixels.
    pub mark: Option<(f32, f32, f32, f32)>,
    /// The person is asked whether to discard the comment typed in the box: true when the viewer
    /// closes after it, as the close button asked.
    pub asking: Option<bool>,
    /// Where the picture's first pixel is in the window, and its scale, from the last frame.
    place: Cell<(f32, f32, f32)>,
    /// The scale that fits the pictures to a pane, from the last frame.
    fit_scale: Cell<f32>,
    /// Each picture's size in its own pixels, read from its header the first time it is shown,
    /// so a task with many pictures opens without reading them all.
    sizes: RefCell<HashMap<String, Option<(u32, u32)>>>,
    /// What the last frame drew: a pane's size, and the picture's size at zoom 1. For the
    /// actions that have no pointer to measure from.
    frame: Cell<(f32, f32, f32, f32)>,
    /// Where the list of pictures to compare with is scrolled.
    picker: gpui::UniformListScrollHandle,
}

/// How far one arrow moves or sizes the keyed box, in picture pixels; how far Option with an
/// arrow moves the picture, in points; how far `[` or `]` moves the divider, as a share.
const BOX_STEP: f32 = 16.0;
const PAN_STEP: f32 = 48.0;
const SPLIT_STEP: f32 = 0.05;

/// Two pictures compared.
pub struct Diff {
    pub a: String,
    pub b: String,
    pub result: Option<Result<Marks, String>>,
}

/// Where two pictures differ.
#[derive(Clone)]
pub struct Marks {
    /// A picture to lay over both: dark over what is the same, clear over each change.
    pub mask: PathBuf,
    /// The changes, each as the box around it in picture pixels (x, y, width, height), from the
    /// top down. Changes a few pixels apart are one change.
    pub regions: Vec<(u32, u32, u32, u32)>,
    /// The area compared, in picture pixels: the part both pictures have.
    pub area: (u32, u32),
    /// The share of that area's pixels that differ.
    pub share: f32,
    /// Both pictures' sizes in pixels.
    pub sizes: ((u32, u32), (u32, u32)),
}

impl Lightbox {
    pub fn new(shots: Vec<String>, at: usize) -> Self {
        Lightbox {
            about: None,
            own: false,
            task: None,
            noting: false,
            keyed: false,
            boxing: None,
            box_shift: 0.0,
            mark: None,
            asking: None,
            place: Cell::new((0.0, 0.0, 1.0)),
            at: at.min(shots.len().saturating_sub(1)),
            shots,
            other: None,
            picking: false,
            picked: HashMap::new(),
            zoom: 1.0,
            pan: (0.0, 0.0),
            drag: None,
            marks: false,
            diff: None,
            swipe: false,
            split: 0.5,
            sliding: false,
            change: None,
            hovered: None,
            notes: 0,
            fit_scale: Cell::new(1.0),
            sizes: RefCell::default(),
            frame: Cell::new((1.0, 1.0, 1.0, 1.0)),
            picker: gpui::UniformListScrollHandle::new(),
        }
    }

    /// Forgets what was read of a picture drawn again: its size, and a comparison it is in.
    /// True when that comparison is gone.
    pub fn forget(&mut self, shot: &str) -> bool {
        self.sizes.get_mut().remove(shot);
        let compared = self.diff.as_ref().is_some_and(|d| d.a == shot || d.b == shot);
        if compared {
            self.diff = None;
        }
        compared
    }

    fn size(&self, shot: &str) -> (f32, f32) {
        let known = self.sizes.borrow().get(shot).copied();
        let read = known.unwrap_or_else(|| {
            let read = if self.own { image::image_dimensions(shot).ok() } else { crate::picture::check(std::path::Path::new(shot)).ok() };
            self.sizes.borrow_mut().insert(shot.to_string(), read);
            read
        });
        read.map(|(w, h)| (w as f32, h as f32)).unwrap_or((1600.0, 1000.0))
    }

    /// The point of the shown picture, in its own pixels, under a point of the window.
    pub fn pixel_at(&self, x: f32, y: f32) -> (f32, f32) {
        let (left, top, scale) = self.place.get();
        let (w, h) = self.shots.get(self.at).map(|s| self.size(s)).unwrap_or((1.0, 1.0));
        (((x - left) / scale).clamp(0.0, w), ((y - top) / scale).clamp(0.0, h))
    }

    /// The box drawn on the shown picture as whole pixels: left, top, right, bottom.
    pub fn marked(&self) -> Option<(u32, u32, u32, u32)> {
        let (a, b, c, d) = self.mark?;
        Some((a.min(c).round() as u32, b.min(d).round() as u32, a.max(c).round() as u32, b.max(d).round() as u32))
    }

    #[cfg(test)]
    fn shown_size(&self) -> (u32, u32) {
        let (w, h) = self.shots.get(self.at).map(|s| self.size(s)).unwrap_or((0.0, 0.0));
        (w as u32, h as u32)
    }

    /// The pair a comparison shows, left then right.
    pub fn pair(&self) -> Option<(String, String)> {
        Some((self.shots.get(self.at)?.clone(), self.shots.get(self.other?)?.clone()))
    }

    pub fn fit(&mut self) {
        self.zoom = 1.0;
        self.pan = (0.0, 0.0);
    }

    /// Zooms by `by`, keeping the point at `around` (measured from the pane's center) in place.
    pub fn zoom_at(&mut self, by: f32, around: (f32, f32)) {
        let (_, _, bw, bh) = self.frame.get();
        let next = (self.zoom * by).clamp(0.5, 32.0);
        let (was, now) = ((bw * self.zoom, bh * self.zoom), (bw * next, bh * next));
        // The fraction of the picture under the pointer stays under it.
        let u = ((around.0 - self.pan.0 + was.0 / 2.0) / was.0, (around.1 - self.pan.1 + was.1 / 2.0) / was.1);
        self.pan = (around.0 - u.0 * now.0 + now.0 / 2.0, around.1 - u.1 * now.1 + now.1 / 2.0);
        self.zoom = next;
        self.hold();
    }

    /// One picture pixel on one screen pixel.
    pub fn actual(&mut self, scale_factor: f32) {
        self.zoom = (1.0 / (scale_factor * self.fit_scale.get())).clamp(0.5, 32.0);
        self.hold();
    }

    pub fn move_by(&mut self, dx: f32, dy: f32) {
        self.pan = (self.pan.0 + dx, self.pan.1 + dy);
        self.hold();
    }

    /// Keeps the picture from leaving its pane: it moves only as far as it is larger.
    fn hold(&mut self) {
        let (pw, ph, bw, bh) = self.frame.get();
        let (mx, my) = (((bw * self.zoom - pw) / 2.0).max(0.0), ((bh * self.zoom - ph) / 2.0).max(0.0));
        self.pan = (self.pan.0.clamp(-mx, mx), self.pan.1.clamp(-my, my));
    }

    /// Return with no change chosen: puts a comment box on the middle of the shown picture, a
    /// quarter of it, for the arrows to move. False when no comment can be written here or a box
    /// is there already.
    pub fn key_box(&mut self) -> bool {
        if self.note_place().is_none() || self.picking || self.mark.is_some() || self.asking.is_some() {
            return false;
        }
        let Some((w, h)) = self.shots.get(self.at).map(|s| self.size(s)) else { return false };
        self.noting = true;
        self.boxing = None;
        self.box_shift = 0.0;
        self.mark = Some((w * 0.375, h * 0.375, w * 0.625, h * 0.625));
        self.keyed = true;
        true
    }

    /// Whether the arrows move the box Return put on the picture.
    pub fn box_keyed(&self) -> bool {
        self.keyed && self.noting && self.mark.is_some() && self.boxing.is_none() && self.asking.is_none()
    }

    /// Moves the keyed box by picture pixels, or with `size` moves only its right and bottom
    /// edges. The box stays inside the picture and at least `BOX_LEAST` pixels each way.
    pub fn box_step(&mut self, dx: f32, dy: f32, size: bool) {
        const BOX_LEAST: f32 = 8.0;
        let (Some((a, b, c, d)), Some((w, h))) = (self.mark, self.shots.get(self.at).map(|s| self.size(s))) else { return };
        let (l, t, r, bt) = (a.min(c), b.min(d), a.max(c), b.max(d));
        self.mark = Some(if size {
            (l, t, (r + dx).clamp((l + BOX_LEAST).min(w), w), (bt + dy).clamp((t + BOX_LEAST).min(h), h))
        } else {
            let (mx, my) = (dx.clamp(-l, (w - r).max(0.0)), dy.clamp(-t, (h - bt).max(0.0)));
            (l + mx, t + my, r + mx, bt + my)
        });
    }

    /// `[` and `]`: moves the divider of a comparison in one pane. False with no divider.
    pub fn slide(&mut self, by: f32) -> bool {
        if !self.swipe || self.other.is_none() {
            return false;
        }
        self.split = (self.split + by).clamp(0.0, 1.0);
        true
    }

    fn reset_selection(&mut self) {
        self.keyed = false;
        self.mark = None;
        self.boxing = None;
        self.change = None;
        self.hovered = None;
    }

    /// What one Escape does: it closes the front layer and says true, or says false when only the
    /// viewer is left. The order: the question about a typed comment (kept), the comment's box
    /// (asked first when it has `typed` text), drawing, the picker, the comparison, the zoom.
    pub fn dismiss(&mut self, typed: bool) -> bool {
        if self.asking.take().is_some() {
            return true;
        }
        // While the picker shows, the drawing tools are hidden and wait under it.
        if self.noting && !self.picking {
            if self.mark.is_some() && typed {
                self.asking = Some(false);
            } else if self.mark.take().is_none() {
                self.noting = false;
            }
            self.boxing = None;
            return true;
        }
        if self.picking || self.other.is_some() {
            self.compare();
            return true;
        }
        if self.zoom != 1.0 || self.pan != (0.0, 0.0) {
            self.fit();
            return true;
        }
        false
    }

    /// Where a comment on these pictures goes: the words of the button that adds it, the same
    /// with its key, and the place it waits. None when the pictures belong to no conversation.
    pub fn note_place(&self) -> Option<(&'static str, &'static str, &'static str)> {
        Some(match self.about.as_ref()? {
            (true, _, _) => ("Add to the review", "Add to the review\u{a0}\u{a0}⏎", "the review"),
            // No task or fork named: the project's own conversation, or the Screens view's.
            (false, _, name) if name.is_empty() => {
                ("Add to the Super Agent’s message", "Adds to the Super Agent’s message\u{a0}\u{a0}⏎", "the Super Agent’s message")
            }
            _ => ("Add to the task’s message", "Add to the task’s message\u{a0}\u{a0}⏎", "the task’s message"),
        })
    }

    /// Turns the comparison on. The second picture is this one's named before or after, or the
    /// only other picture there is. With neither, the person picks it: see `picking`.
    pub fn compare(&mut self) {
        self.reset_selection();
        if self.other.take().is_some() || std::mem::take(&mut self.picking) || self.shots.len() < 2 {
            self.marks = false;
            return self.fit();
        }
        // The picture this one is compared with, and whether it goes on the left: a result is
        // compared with the view before the change, or with the result before it; the picture
        // from before the change is compared with the current result.
        let places = shot_places(&self.shots);
        let twin = places[self.at].as_ref().and_then(|(what, stage)| {
            let same = |i: &usize| places[*i].as_ref().is_some_and(|(w, _)| w == what) && *i != self.at;
            let version = |i: usize| match places[i] {
                Some((_, ShotStage::Version(n))) => Some(n),
                _ => None,
            };
            let others = (0..places.len()).filter(same);
            match stage {
                ShotStage::Before => others.filter(|i| version(*i).is_some()).max_by_key(|i| version(*i)).map(|i| (false, i)),
                ShotStage::Version(n) => {
                    let before = (0..places.len()).filter(same).find(|i| matches!(places[*i], Some((_, ShotStage::Before))));
                    before.or_else(|| others.filter(|i| version(*i).is_some_and(|v| v < *n)).max_by_key(|i| version(*i))).map(|i| (true, i))
                }
            }
        });
        match twin {
            // The older picture on the left, the newer on the right.
            Some((true, older)) => {
                self.other = Some(self.at);
                self.at = older;
            }
            Some((false, newer)) => self.other = Some(newer),
            None if self.shots.len() == 2 => self.other = Some(1 - self.at),
            None => self.picking = true,
        }
        self.marks = true;
        self.fit();
    }

    /// Shows two chosen pictures compared, `left` beside `right`, with their differences marked.
    pub fn compare_pair(&mut self, left: usize, right: usize) {
        self.reset_selection();
        self.picking = false;
        (self.at, self.other) = (left.min(self.shots.len().saturating_sub(1)), Some(right.min(self.shots.len().saturating_sub(1))));
        self.marks = true;
        self.fit();
    }

    /// The changes marked on the pictures shown: none unless Differences is on and the comparison
    /// of this pair found some.
    fn regions(&self) -> Option<&[(u32, u32, u32, u32)]> {
        let (a, b) = self.pair().filter(|_| self.marks)?;
        let d = self.diff.as_ref().filter(|d| d.a == a && d.b == b)?;
        d.result.as_ref()?.as_ref().ok().map(|m| m.regions.as_slice()).filter(|r| !r.is_empty())
    }

    /// Opens the comment form with its box on change `i`, as if the person had drawn it there.
    /// False when no such change is marked.
    pub fn note_change(&mut self, i: usize) -> bool {
        if self.note_place().is_none() || self.picking {
            return false;
        }
        let Some(&(x, y, w, h)) = self.regions().and_then(|r| r.get(i)) else { return false };
        self.noting = true;
        self.boxing = None;
        self.keyed = false;
        self.mark = Some((x as f32, y as f32, (x + w) as f32, (y + h) as f32));
        self.change = Some(i);
        true
    }

    /// A click at a point of the picture, in its pixels: opens the comment form on the marked
    /// change there. False when the point is in no change.
    pub fn note_change_at(&mut self, p: (f32, f32)) -> bool {
        // A change's outline stands a few points outside it, and a click on the outline counts.
        let slack = CHANGE_PAD / self.place.get().2.max(0.01);
        match self.regions().and_then(|r| change_at(r, p, slack)) {
            Some(i) => self.note_change(i),
            None => false,
        }
    }

    /// Goes to the next or previous change: centers it and zooms until it is easy to read.
    pub fn go_change(&mut self, by: isize, scale_factor: f32) {
        let Some(regions) = self.regions().map(|r| r.to_vec()) else { return };
        let n = regions.len() as isize;
        let at = match self.change {
            Some(at) => (at as isize + by).rem_euclid(n) as usize,
            None if by < 0 => regions.len() - 1,
            None => 0,
        };
        self.change = Some(at);
        let (x, y, w, h) = regions[at];
        let (pw, ph, bw, bh) = self.frame.get();
        let fit = self.fit_scale.get();
        // The change takes up to half the pane, at no more than twice its real pixels.
        let most = (2.0 / (fit * scale_factor)).max(1.0);
        self.zoom = (pw * 0.5 / (w as f32 * fit)).min(ph * 0.5 / (h as f32 * fit)).clamp(1.0, most);
        let (cx, cy) = (x as f32 + w as f32 / 2.0, y as f32 + h as f32 / 2.0);
        self.pan = (bw * self.zoom / 2.0 - cx * fit * self.zoom, bh * self.zoom / 2.0 - cy * fit * self.zoom);
        self.hold();
    }

    pub fn set_swipe(&mut self, on: bool) {
        self.swipe = on;
        self.split = 0.5;
        self.fit();
    }

    /// The person's choice of the second picture.
    pub fn pick(&mut self, other: usize) {
        if other != self.at && other < self.shots.len() {
            self.reset_selection();
            self.other = Some(other);
            self.picking = false;
            self.marks = true;
            self.fit();
        }
    }

    /// Moves one side to its next or previous picture.
    pub fn step(&mut self, right_side: bool, by: isize) {
        let n = self.shots.len() as isize;
        let slot = if right_side { self.other.as_mut() } else { Some(&mut self.at) };
        if let Some(slot) = slot {
            *slot = (*slot as isize + by).rem_euclid(n.max(1)) as usize;
        }
        self.reset_selection();
        if self.other.is_none() {
            self.fit();
        }
    }
}

/// How far a change's outline stands outside the change, in points.
const CHANGE_PAD: f32 = 5.0;

/// The change a point is in, with `slack` pixels around each: the smallest when they overlap,
/// none when the point is in no change. Points and changes are in picture pixels.
fn change_at(regions: &[(u32, u32, u32, u32)], (px, py): (f32, f32), slack: f32) -> Option<usize> {
    let inside = |&(x, y, w, h): &(u32, u32, u32, u32)| {
        let (x, y, w, h) = (x as f32, y as f32, w as f32, h as f32);
        px >= x - slack && px <= x + w + slack && py >= y - slack && py <= y + h + slack
    };
    regions.iter().enumerate().filter(|(_, r)| inside(r)).min_by_key(|(_, r)| r.2 as u64 * r.3 as u64).map(|(i, _)| i)
}

pub fn compare(a: &str, b: &str) -> Result<Marks, String> {
    compare_as(a, b, false)
}

/// Both sizes, for the line that tells how two pictures differ. Nothing when they are the same.
fn sizes_apart(m: &Marks) -> String {
    let ((aw, ah), (bw, bh)) = m.sizes;
    if m.sizes.0 == m.sizes.1 { String::new() } else { format!(" · {aw}×{ah} and {bw}×{bh}") }
}

/// `compare`; `own` for pictures the person chose (`Lightbox::own`).
pub fn compare_as(a: &str, b: &str, own: bool) -> Result<Marks, String> {
    // Each is measured before it is decoded, unless the person chose the pictures: a box wrote
    // these files. The file is read once, and what was measured is what is decoded.
    let open = |p: &str| {
        let name = p.rsplit('/').next().unwrap_or(p);
        if own {
            return image::open(p).map(|i| i.to_rgba8()).map_err(|e| format!("{name}: {e}"));
        }
        let (_, bytes) = crate::picture::read(std::path::Path::new(p)).map_err(|why| format!("{name}: {why}"))?;
        image::load_from_memory(&bytes).map(|i| i.to_rgba8()).map_err(|e| format!("{name}: {e}"))
    };
    let (ia, ib) = (open(a)?, open(b)?);
    let diff = crate::shot_diff::compare(&ia, &ib)?;
    use std::hash::{Hash, Hasher};
    let mut key = std::hash::DefaultHasher::new();
    "regions-2".hash(&mut key);
    for p in [a, b] {
        p.hash(&mut key);
        std::fs::metadata(p).ok().and_then(|m| m.modified().ok()).hash(&mut key);
    }
    let folder = PathBuf::from(std::env::var("HOME").unwrap_or_default()).join(".cache/coop-gui/diff");
    std::fs::create_dir_all(&folder).map_err(|e| e.to_string())?;
    let file = folder.join(format!("{:016x}.png", key.finish()));
    diff.mask.save(&file).map_err(|e| e.to_string())?;
    Ok(Marks { mask: file, regions: diff.regions, area: diff.area, share: diff.share, sizes: (ia.dimensions(), ib.dimensions()) })
}

/// An icon button as a part of a `segmented` group: the group draws the corners, and the part
/// fills the height inside its border.
fn icon_part(id: &'static str, glyph: Glyph, label: &'static str) -> gpui::Stateful<Div> {
    icon_button(id, glyph, label).rounded_none().h_full()
}

/// A change number's height, in points.
const NUMBER: f32 = 18.0;

/// Where a change box's number goes, in pane points: above the box's top left corner; below the
/// box when above would leave the pane or cover `avoid`, the other number shown; inside the box
/// when neither fits. It never leaves the pane sideways. `b` is the box (left, top, width,
/// height), `w` the number's width, `pane` the pane's width and height.
fn number_spot(b: (f32, f32, f32, f32), w: f32, pane: (f32, f32), avoid: Option<(f32, f32, f32)>) -> (f32, f32) {
    const GAP: f32 = 3.0;
    let x = (b.0 - 1.0).min(pane.0 - w - 2.0).max(2.0);
    let fits = |&(x, y): &(f32, f32)| {
        x >= 2.0
            && x + w <= pane.0 - 2.0
            && y >= 2.0
            && y + NUMBER <= pane.1 - 2.0
            && avoid.is_none_or(|(ax, ay, aw)| x + w + GAP <= ax || ax + aw + GAP <= x || y + NUMBER + GAP <= ay || ay + NUMBER + GAP <= y)
    };
    let inside = (b.1 + GAP).min(pane.1 - NUMBER - 2.0).max(2.0);
    let ys = [b.1 - NUMBER - GAP, b.1 + b.3 + GAP, inside];
    // Last, beside the other number at the same height.
    let beside = avoid.map(|(ax, _, aw)| [ax + aw + GAP, ax - w - GAP]).unwrap_or([x, x]);
    ys.iter().map(|y| (x, *y)).chain(ys.iter().flat_map(|y| beside.map(|bx| (bx, *y)))).find(fits).unwrap_or((x, inside))
}

/// A change number's width for its text, at the 11.5 point bold figures it is drawn in.
fn number_width(n: usize) -> f32 {
    (n.to_string().len() as f32 * 7.0 + 10.0).max(NUMBER)
}

/// What discarding the viewer's typed comment loses: the comment, named by its first words
/// (drawn as plain text), and its box.
fn discard_note_detail(typed: &str) -> String {
    let words: Vec<&str> = typed.split_whitespace().collect();
    let first = words.iter().take(6).copied().collect::<Vec<_>>().join(" ");
    match words.len() {
        0 => "The box you drew is lost.".into(),
        1..=6 => format!("Your comment “{first}” and its box are lost."),
        _ => format!("Your comment “{first}…” and its box are lost."),
    }
}

fn name_of(path: &str) -> String {
    shot_name(path)
}

pub fn render(shell: &Shell, window: &mut Window, cx: &mut Context<Shell>) -> Option<gpui::Stateful<Div>> {
    let view = shell.lightbox.as_ref()?;
    let left = view.shots.get(view.at)?.clone();
    let right = view.other.and_then(|i| view.shots.get(i).cloned());
    let picking = view.picking && right.is_none();
    let comparing = right.is_some();
    let many = view.shots.len() > 1;

    // The panes, from the window's size: a bar of 52 on top, then one pane or two.
    const BAR: f32 = 52.0;
    const EDGE: f32 = 16.0;
    const GAP: f32 = 12.0;
    let viewport = window.viewport_size();
    let (vw, vh) = (f32::from(viewport.width), f32::from(viewport.height));
    let panes: Vec<&String> = std::iter::once(&left).chain(right.iter()).collect();
    // While the second picture is being picked, its half of the window holds the choices; under
    // a divider both pictures share one pane.
    let swipe = view.swipe && comparing;
    let halves = if picking {
        2.0
    } else if swipe {
        1.0
    } else {
        panes.len() as f32
    };
    let pw = ((vw - 2.0 * EDGE - GAP * (halves - 1.0)) / halves).max(80.0);
    let ph = (vh - BAR - EDGE).max(80.0);
    // Both pictures share one scale, set by the larger, so the same pixel is at the same place.
    let (rw, rh) = panes.iter().map(|p| view.size(p)).fold((1.0f32, 1.0f32), |m, s| (m.0.max(s.0), m.1.max(s.1)));
    let sf = window.scale_factor();
    let fit = (pw / rw).min(ph / rh).min(1.0 / sf);
    let (bw, bh) = (rw * fit, rh * fit);
    view.frame.set((pw, ph, bw, bh));
    view.fit_scale.set(fit);
    let scale = fit * view.zoom;
    let origin = (pw / 2.0 - bw * view.zoom / 2.0 + view.pan.0, ph / 2.0 - bh * view.zoom / 2.0 + view.pan.1);
    view.place.set((EDGE + origin.0, BAR + origin.1, scale));
    let noting = view.noting && !picking;
    // Comments go to a conversation; pictures that belong to none take no comment.
    let commenting = view.note_place().is_some() && !picking;
    let marks = view
        .diff
        .as_ref()
        .filter(|d| view.marks && Some((&d.a, &d.b)) == right.as_ref().map(|r| (&left, r)))
        .and_then(|d| d.result.clone())
        .and_then(|r| r.ok());
    let pink = theme::diff_mark();

    // A picture the app does not decode shows the mark and the reason where it would be.
    // One a box wrote is drawn from the bytes that were checked, never from its path again.
    let picture = |path: &String| match if view.own {
        Ok(gpui::ImageSource::from(PathBuf::from(path.as_str())))
    } else {
        crate::picture::picture(std::path::Path::new(path.as_str())).map(|p| p.source())
    } {
        Ok(source) => {
            let (iw, ih) = view.size(path);
            gpui::img(source)
                .absolute()
                .left(px(origin.0))
                .top(px(origin.1))
                .w(px(iw * scale))
                .h(px(ih * scale))
                .object_fit(gpui::ObjectFit::Fill)
                // The header was fine and the rest is not, or the file is gone.
                .with_fallback(|| super::tasks::picture_refused(crate::picture::Refused::Unreadable).into_any_element())
                .into_any_element()
        }
        Err(why) => div().absolute().left_0().top_0().w(px(pw)).h(px(ph)).child(super::tasks::picture_refused(why)).into_any_element(),
    };
    // What marks the changes on a picture: everything else dimmed, and a box around each. The
    // one the view went to is drawn heavier; it and the one under the pointer carry their
    // numbers, placed so they stay in the pane and clear of each other.
    let boxed = |(x, y, w, h): (u32, u32, u32, u32)| {
        let pad = CHANGE_PAD;
        (origin.0 + x as f32 * scale - pad, origin.1 + y as f32 * scale - pad, w as f32 * scale + 2.0 * pad, h as f32 * scale + 2.0 * pad)
    };
    let numbers: Vec<(usize, (f32, f32))> = marks
        .as_ref()
        .map(|m| {
            let mut placed: Vec<(usize, (f32, f32))> = Vec::new();
            for i in [view.change, view.hovered.filter(|h| Some(*h) != view.change)].into_iter().flatten() {
                let Some(r) = m.regions.get(i) else { continue };
                let avoid = placed.first().map(|(j, (x, y))| (*x, *y, number_width(j + 1)));
                placed.push((i, number_spot(boxed(*r), number_width(i + 1), (pw, ph), avoid)));
            }
            placed
        })
        .unwrap_or_default();
    let marked = |d: gpui::Stateful<Div>, cx: &mut Context<Shell>| -> gpui::Stateful<Div> {
        let Some(m) = marks.as_ref() else { return d };
        let current = view.change.filter(|&c| c >= 400).and_then(|c| m.regions.get(c).map(|r| (c, r)));
        d.child(
            gpui::img(m.mask.clone())
                .absolute()
                .left(px(origin.0))
                .top(px(origin.1))
                .w(px(m.area.0 as f32 * scale))
                .h(px(m.area.1 as f32 * scale))
                .object_fit(gpui::ObjectFit::Fill),
        )
        // The first 400 boxes, and always the one the view went to.
        .children(m.regions.iter().enumerate().take(400).chain(current).map(|(i, r)| {
            let on = view.change == Some(i);
            let (l, t, w, h) = boxed(*r);
            crate::controls::probe(div(), || format!("change box {i}"))
                .id(("change-box", i))
                .absolute()
                .left(px(l))
                .top(px(t))
                .w(px(w))
                .h(px(h))
                .rounded(px(theme::RADIUS_6))
                .map(|d| if on { d.border_2() } else { d.border_1() })
                .border_color(if on { pink } else { alpha(pink, 0.75) })
                // A click on a change opens the comment form on it: see the window's mouse up.
                .when(commenting && !noting && view.drag.is_none(), |d| d.cursor_pointer())
                .when(commenting, |d| d.tipped(if on { "Starts a comment on this change\u{a0}\u{a0}⏎" } else { "Starts a comment on this change" }))
                .on_hover(cx.listener(move |this, over: &bool, _, cx| {
                    if let Some(view) = this.lightbox.as_mut() {
                        if *over {
                            view.hovered = Some(i);
                        } else if view.hovered == Some(i) {
                            view.hovered = None;
                        }
                    }
                    cx.notify();
                }))
        }))
        // Over the boxes, so a number is never under a neighbor's outline.
        .children(numbers.iter().map(|&(i, (x, y))| {
            let on = view.change == Some(i);
            div()
                .absolute()
                .left(px(x))
                .top(px(y))
                .h(px(NUMBER))
                .w(px(number_width(i + 1)))
                .flex()
                .items_center()
                .justify_center()
                .rounded(px(theme::RADIUS_4))
                .bg(if on { pink } else { alpha(pink, 0.85) })
                .type_xs()
                .font_weight(FontWeight::SEMIBOLD)
                .font_features(theme::tnum())
                .text_color(gpui::white())
                .child((i + 1).to_string())
        }))
    };
    // In a comparison each picture says which one it is and can be swapped for the next.
    let label = |i: usize, path: &String, cx: &mut Context<Shell>| {
        let side = shot_label(path);
        let step = |id: (&'static str, usize), glyph: Glyph, by: isize, cx: &mut Context<Shell>| {
            action(id)
                .size(px(24.))
                .flex()
                .items_center()
                .justify_center()
                .rounded(px(theme::RADIUS_6))
                .hover(|s| s.bg(theme::wash_pressed()))
                .child(icon(glyph, theme::ICON_SM, theme::body()))
                .on_mouse_down(MouseButton::Left, |_, _, cx| cx.stop_propagation())
                .on_click(cx.listener(move |this, _, _, cx| {
                    cx.stop_propagation();
                    this.lightbox_step(i == 1, by, cx);
                }))
        };
        div()
            .absolute()
            .bottom(px(10.))
            .max_w(px(pw / 2.0 - 30.))
            .h(px(30.))
            .pl(px(theme::SPACE_8))
            .pr(px(if view.shots.len() > 2 { theme::SPACE_4 } else { theme::SPACE_12 }))
            .flex()
            .items_center()
            .gap(px(theme::SPACE_8))
            .rounded(px(theme::RADIUS_8))
            .bg(alpha(theme::bg(), 0.86))
            .border_1()
            .border_color(theme::border_float())
            .occlude()
            .when_some(side, |d, side| {
                d.child(
                    div()
                        .flex_none()
                        .type_sm()
                        .font_weight(FontWeight::SEMIBOLD)
                        .text_color(if side == "Before" { theme::body() } else { theme::success() })
                        .child(side),
                )
            })
            .child(
                div()
                    .id(("picture-name", i))
                    .min_w_0()
                    .type_sm()
                    .text_color(theme::muted())
                    .clipped_as(name_of(path), path.clone()),
            )
            // Which picture of how many, so the arrows have a known end either way. Two pictures
            // side by side leave nothing to step to.
            .when(view.shots.len() > 2, |d| {
                let at = if i == 1 { view.other } else { Some(view.at) }.unwrap_or(0);
                d.child(div().flex_none().type_sm().font_features(theme::tnum()).text_color(theme::muted()).child(format!("{} of {}", at + 1, view.shots.len())))
            })
            .when(view.shots.len() > 2, |d| {
                d.child(div().flex().flex_none().child(step(("pane-prev", i), Glyph::Left, -1, cx)).child(step(
                    ("pane-next", i),
                    Glyph::Right,
                    1,
                    cx,
                )))
            })
    };
    // A pane: it clips its picture and takes the pointer for moving and zooming it.
    let stage = |i: usize, cx: &mut Context<Shell>| {
        let center = (EDGE + i as f32 * (pw + GAP) + pw / 2.0, BAR + ph / 2.0);
        div()
            .id(("shot-pane", i))
            .absolute()
            .left(px(EDGE + i as f32 * (pw + GAP)))
            .top(px(BAR))
            .w(px(pw))
            .h(px(ph))
            .overflow_hidden()
            .rounded(px(theme::RADIUS_10))
            .bg(theme::inset())
            .border_1()
            .border_color(theme::rule())
            .cursor(if noting {
                gpui::CursorStyle::Crosshair
            } else if view.drag.is_some() {
                gpui::CursorStyle::ClosedHand
            } else {
                gpui::CursorStyle::OpenHand
            })
            // keys: none, the picture is panned by a drag
            .on_mouse_down(
                MouseButton::Left,
                cx.listener(move |this, e: &gpui::MouseDownEvent, window, cx| {
                    let at = (f32::from(e.position.x), f32::from(e.position.y));
                    let sf = window.scale_factor();
                    if let Some(view) = this.lightbox.as_mut() {
                        if view.noting && !view.picking && e.click_count > 1 {
                            // A double click draws nothing, and keeps the box its first click put on a change.
                        } else if view.noting && !view.picking {
                            // The second pane of a comparison shows the same place, one pane over.
                            view.box_shift = if view.swipe { 0.0 } else { i as f32 * (pw + GAP) };
                            let p = view.pixel_at(at.0 - view.box_shift, at.1);
                            view.boxing = Some(p);
                            view.keyed = false;
                            view.mark = Some((p.0, p.1, p.0, p.1));
                        } else if e.click_count == 2 {
                            // A double click goes between the whole picture and its real pixels, at the pointer.
                            if (view.zoom - 1.0).abs() < 0.01 {
                                let (_, _, bw, _) = view.frame.get();
                                let to = (view.size(&view.shots[view.at]).0 / sf / bw).max(2.0);
                                view.zoom_at(to, (at.0 - center.0, at.1 - center.1));
                            } else {
                                view.fit();
                            }
                        } else {
                            view.drag = Some((at, view.pan));
                        }
                    }
                    cx.notify();
                }),
            )
            .on_scroll(cx.listener(move |this, e: &gpui::ScrollEvent, _, cx| {
                let d = e.delta.pixel_delta(px(16.));
                let (dx, dy) = (f32::from(d.x), f32::from(d.y));
                if let Some(view) = this.lightbox.as_mut() {
                    if e.modifiers.platform || e.modifiers.control {
                        view.zoom_at((dy * 0.01).exp(), (f32::from(e.position.x) - center.0, f32::from(e.position.y) - center.1));
                    } else {
                        view.move_by(dx, dy);
                    }
                }
                cx.stop_propagation();
                cx.notify();
            }))
            .on_pinch(cx.listener(move |this, e: &gpui::PinchEvent, _, cx| {
                if let Some(view) = this.lightbox.as_mut() {
                    view.zoom_at(1.0 + e.delta, (f32::from(e.position.x) - center.0, f32::from(e.position.y) - center.1));
                }
                cx.notify();
            }))
    };
    let stages: Vec<gpui::Stateful<Div>> = match (&right, swipe) {
        // One pane: the newer picture, and over its left part the older one, up to the divider.
        (Some(newer), true) => {
            let at = (view.split.clamp(0.0, 1.0) * pw).round();
            let grab = |id: &'static str, cx: &mut Context<Shell>| {
                // keys: none, the divider is dragged
                div().id(id).cursor(gpui::CursorStyle::ResizeLeftRight).on_mouse_down(
                    MouseButton::Left,
                    cx.listener(|this, _, _, cx| {
                        if let Some(view) = this.lightbox.as_mut() {
                            view.sliding = true;
                        }
                        cx.stop_propagation();
                        cx.notify();
                    }),
                )
            };
            let pane = stage(0, cx)
                .child(picture(newer))
                .child(div().absolute().left_0().top_0().w(px(at)).h(px(ph)).overflow_hidden().bg(theme::inset()).child(picture(&left)));
            vec![
                marked(pane, cx)
                    .when_some(view.marked().filter(|_| noting), |d, (l, t, r, b)| {
                        d.child(
                            div()
                                .absolute()
                                .left(px(origin.0 + l as f32 * scale))
                                .top(px(origin.1 + t as f32 * scale))
                                .w(px((r - l) as f32 * scale))
                                .h(px((b - t) as f32 * scale))
                                .rounded(px(theme::RADIUS_2))
                                .border_2()
                                .border_color(theme::attention())
                                .bg(alpha(theme::attention(), 0.10)),
                        )
                    })
                    .child(
                        grab("swipe-line", cx)
                            .absolute()
                            .left(px(at - 8.))
                            .top_0()
                            .w(px(16.))
                            .h(px(ph))
                            .flex()
                            .justify_center()
                            .child(div().w(px(2.)).h_full().bg(gpui::white().opacity(0.9))),
                    )
                    .child(
                        grab("swipe-grip", cx)
                            .absolute()
                            .left(px(at - 17.))
                            .top(px(ph / 2.0 - 17.))
                            .size(px(34.))
                            .flex()
                            .items_center()
                            .justify_center()
                            .rounded_full()
                            .bg(gpui::white())
                            .shadow(vec![gpui::BoxShadow {
                                color: gpui::black().opacity(0.45),
                                offset: gpui::point(px(0.), px(2.)),
                                blur_radius: px(10.),
                                spread_radius: px(0.),
                                inset: false,
                            }])
                            .child(icon(Glyph::Left, theme::ICON_SM, theme::bg()))
                            .child(icon(Glyph::Right, theme::ICON_SM, theme::bg())),
                    )
                    .child(label(0, &left, cx).left(px(10.)))
                    .child(label(1, newer, cx).right(px(10.))),
            ]
        }
        _ => panes
            .iter()
            .enumerate()
            .map(|(i, path)| {
                marked(stage(i, cx).child(picture(path)), cx).when(comparing, |d| d.child(label(i, path, cx).left(px(10.)))).when_some(
                    view.marked().filter(|_| noting),
                    |d, (l, t, r, b)| {
                        d.child(
                            div()
                                .absolute()
                                .left(px(origin.0 + l as f32 * scale))
                                .top(px(origin.1 + t as f32 * scale))
                                .w(px((r - l) as f32 * scale))
                                .h(px((b - t) as f32 * scale))
                                .rounded(px(theme::RADIUS_2))
                                .border_2()
                                .border_color(theme::attention())
                                .bg(alpha(theme::attention(), 0.10)),
                        )
                    },
                )
            })
            .collect(),
    };

    let percent = (scale * sf * 100.0).round() as i32;
    let compared = view.diff.as_ref().filter(|d| comparing && view.marks && Some((&d.a, &d.b)) == right.as_ref().map(|r| (&left, r)));
    // A comparison that failed says so in a notice under the bar, not in the bar's words.
    let failed = compared.and_then(|d| d.result.as_ref()).and_then(|r| r.as_ref().err()).cloned();
    let alike = compared.and_then(|d| d.result.as_ref()).and_then(|r| r.as_ref().ok()).is_some_and(|m| m.regions.is_empty());
    let verdict = compared.and_then(|d| match &d.result {
        None => Some(("Comparing…".to_string(), theme::muted())),
        Some(Err(_)) => None,
        Some(Ok(m)) if m.share == 0.0 => Some((
            if m.sizes.0 == m.sizes.1 { "No difference".to_string() } else { format!("Same where they overlap{}", sizes_apart(m)) },
            theme::success(),
        )),
        Some(Ok(m)) => Some((
            format!(
                "{} · {} of the picture{}",
                if m.regions.len() == 1 { "1 change".to_string() } else { format!("{} changes", m.regions.len()) },
                if m.share < 0.001 { "under 0.1%".to_string() } else { format!("{:.1}%", m.share * 100.0) },
                sizes_apart(m)
            ),
            theme::body(),
        )),
    });
    let side = (!comparing).then(|| shot_label(&left)).flatten();

    Some(
        div()
            .id("lightbox")
            .absolute()
            .top_0()
            .left_0()
            .right_0()
            .bottom_0()
            .occlude()
            .opacity(opening("lightbox", OPEN_QUICK)) // opacity: the viewer fades in as it opens
            .child(opening_frames().absolute())
            .bg(alpha(theme::bg(), 0.97))
            // A drag keeps going when the pointer leaves the pane.
            .on_mouse_move(cx.listener(|this, e: &gpui::MouseMoveEvent, window, cx| {
                let Some(view) = this.lightbox.as_mut() else { return };
                if view.sliding {
                    if e.pressed_button == Some(MouseButton::Left) {
                        let wide = (f32::from(window.viewport_size().width) - 2.0 * EDGE).max(80.0);
                        view.split = ((f32::from(e.position.x) - EDGE) / wide).clamp(0.0, 1.0);
                    } else {
                        view.sliding = false;
                    }
                    return cx.notify();
                }
                if let Some(from) = view.boxing {
                    if e.pressed_button == Some(MouseButton::Left) {
                        let to = view.pixel_at(f32::from(e.position.x) - view.box_shift, f32::from(e.position.y));
                        view.mark = Some((from.0, from.1, to.0, to.1));
                    } else {
                        view.boxing = None;
                    }
                    return cx.notify();
                }
                let Some((from, pan)) = view.drag else { return };
                if e.pressed_button != Some(MouseButton::Left) {
                    view.drag = None;
                } else {
                    view.pan = (pan.0 + f32::from(e.position.x) - from.0, pan.1 + f32::from(e.position.y) - from.1);
                    view.hold();
                }
                cx.notify();
            }))
            // keys: none, the end of that drag
            .on_mouse_up(
                MouseButton::Left,
                cx.listener(move |this, e: &gpui::MouseUpEvent, window, cx| {
                    let mut drawn = false;
                    if let Some(view) = this.lightbox.as_mut() {
                        let up = (f32::from(e.position.x), f32::from(e.position.y));
                        let pressed = view.drag.take();
                        view.sliding = false;
                        if let Some(from) = view.boxing.take() {
                            match view.marked() {
                                Some((l, t, r, b)) if r - l >= 4 && b - t >= 4 => drawn = true,
                                // A click with no drag puts the box on the marked change there, or clears it.
                                _ => {
                                    view.mark = None;
                                    drawn = view.note_change_at(from);
                                }
                            }
                        } else if let Some((at, _)) = pressed.filter(|(at, pan)| {
                            (up.0 - at.0).abs() < 4.0 && (up.1 - at.1).abs() < 4.0 && view.pan == *pan
                        }) {
                            // A click that moved nothing: on a marked change it opens the comment form there.
                            let shift = if view.swipe || at.0 < EDGE + pw + GAP / 2.0 { 0.0 } else { pw + GAP };
                            drawn = view.note_change_at(view.pixel_at(up.0 - shift, up.1));
                        }
                    }
                    if drawn {
                        let focus = this.shot_input.read(cx).focus_handle(cx);
                        window.focus(&focus, cx);
                    }
                    cx.notify();
                }),
            )
            .child(
                div()
                    .absolute()
                    .top_0()
                    .left_0()
                    .right_0()
                    .h(px(BAR))
                    // Clear of the window's own three buttons.
                    .pl(px(92.))
                    .pr(px(EDGE))
                    .flex()
                    .items_center()
                    .gap(px(theme::SPACE_8))
                    .when_some(side, |d, side| {
                        let color = if side == "Before" { theme::body() } else { theme::success() };
                        d.child(chip(side, color))
                    })
                    .when(!comparing, |d| {
                        d.child(div().min_w_0().type_md().text_color(theme::body()).clipped_as(name_of(&left), left.clone()))
                    })
                    .when(many && !comparing && !picking, |d| {
                        d.child(
                            num(format!("{} of {}", view.at + 1, view.shots.len()))
                                .flex_none()
                                .type_base()
                                .text_color(theme::muted()),
                        )
                    })
                    .when_some(verdict, |d, (text, color)| {
                        d.child(div().min_w_0().type_md().font_weight(FontWeight::MEDIUM).text_color(color).clipped(text))
                    })
                    .child(div().flex_1())
                    .child(segmented([
                        icon_part("zoom-out", Glyph::Less, "Zoom out\u{a0}\u{a0}⌘−")
                            .on_click(cx.listener(|this, _, _, cx| this.lightbox_zoom(1.0 / 1.4, cx))),
                        segment("zoom-fit", format!("{percent}%"), false)
                            .min_w(px(56.))
                            .justify_center()
                            .font_features(theme::tnum())
                            .tipped("Fits the picture to the window\u{a0}\u{a0}⌘0")
                            .on_click(cx.listener(|this, _, _, cx| this.lightbox_fit(cx))),
                        icon_part("zoom-in", Glyph::Add, "Zoom in\u{a0}\u{a0}⌘+")
                            .on_click(cx.listener(|this, _, _, cx| this.lightbox_zoom(1.4, cx))),
                        segment("zoom-actual", "1:1", percent == 100)
                            .tipped("One picture pixel per screen pixel")
                            .on_click(cx.listener(|this, _, window, cx| this.lightbox_actual(window, cx))),
                    ]))
                    .when(many, |d| {
                        d.child(
                            toggle_chip("compare", "Compare", None, comparing || picking, theme::cyan())
                                .tipped("Shows this picture beside another one and marks where they differ")
                                .on_click(cx.listener(|this, _, _, cx| this.lightbox_compare(cx))),
                        )
                        .when(comparing, |d| {
                            d.child(segmented([
                                segment("side", "Side by side", !swipe).on_click(cx.listener(|this, _, _, cx| this.lightbox_swipe(false, cx))),
                                segment("swipe", "Swipe", swipe)
                                    .tipped("Both pictures in one place, with a divider to drag across them")
                                    .on_click(cx.listener(|this, _, _, cx| this.lightbox_swipe(true, cx))),
                            ]))
                            // Nothing differs: there is nothing to outline.
                            .when(!alike, |d| d.child(
                                toggle_chip("marks", "Differences", None, view.marks, theme::cyan())
                                    .child(div().size(px(8.)).rounded(px(theme::RADIUS_2)).bg(pink))
                                    .tipped("Outlines each place the two pictures differ and dims the rest")
                                    .on_click(cx.listener(|this, _, _, cx| this.lightbox_marks(cx))),
                            ))
                        })
                    })
                    // One change needs no count and no arrows: it is on screen, and ⌘↓ still goes to it.
                    .when_some(marks.as_ref().filter(|m| m.regions.len() > 1), |d, m| {
                        d.child(segmented([
                            icon_part("change-prev", Glyph::Up, "Previous change\u{a0}\u{a0}⌘↑")
                                .on_click(cx.listener(|this, _, window, cx| this.lightbox_change(-1, window, cx))),
                            div()
                                .id("change-count")
                                .when(view.change.is_some() && commenting, |d| d.tipped("The change shown. Return starts a comment on it"))
                                .min_w(px(46.))
                                .flex()
                                .items_center()
                                .justify_center()
                                .type_base()
                                .font_features(theme::tnum())
                                .text_color(theme::body())
                                .child(match view.change {
                                    Some(at) => format!("{} / {}", at + 1, m.regions.len()),
                                    None => m.regions.len().to_string(),
                                }),
                            icon_part("change-next", Glyph::Down, "Next change\u{a0}\u{a0}⌘↓")
                                .on_click(cx.listener(|this, _, window, cx| this.lightbox_change(1, window, cx))),
                        ]))
                    })
                    .when_some(view.note_place().filter(|_| !picking), |d, (add, _, _)| {
                        // The tool and the button that adds the comment say where it goes in the same words.
                        let lower = add.replacen("Add to", "add it to", 1);
                        d.child(
                            toggle_chip("shot-note", "Comment", None, view.noting, theme::cyan())
                                .tipped(format!("Lets you draw a box on the picture, write what should change there, and {lower}"))
                                .on_click(cx.listener(|this, _, _, cx| {
                                    if let Some(view) = this.lightbox.as_mut() {
                                        view.noting = !view.noting;
                                        view.mark = None;
                                    }
                                    cx.notify();
                                })),
                        )
                    })
                    .child(
                        icon_button("lightbox-close", Glyph::Close, "Closes the viewer\u{a0}\u{a0}Esc").on_click(cx.listener(|this, _, _, cx| this.press_lightbox_close(cx))),
                    ),
            )
            .children(stages)
            // Under the bar: a comparison that failed, and where the comments added wait.
            .child(
                div()
                    .absolute()
                    .top(px(BAR + 12.))
                    .left_0()
                    .right_0()
                    .flex()
                    .flex_col()
                    .items_center()
                    .gap(px(theme::SPACE_8))
                    .when_some(failed, |d, why| {
                        // On the window's ground, so the picture under it does not show through the tint.
                        d.child(div().max_w(px(520.)).rounded(px(theme::RADIUS_10)).bg(theme::bg()).child(notice(Tone::Fail, "Could not compare", why)))
                    })
                    // Escape or the close button over a typed comment: closing would lose it. Cancel
                    // holds the keyboard, so Return keeps the comment; Escape closes the question first.
                    .when(view.asking.is_some(), |d| {
                        let typed = shell.shot_input.read(cx).content.to_string();
                        d.child(
                            div().w(px(520.0f32.min(vw))).rounded(px(theme::RADIUS_10)).bg(theme::bg()).child(confirm_card(
                                Tone::Fail,
                                "Discard this comment?",
                                div().child(discard_note_detail(&typed)),
                                button("shot-note-keep", "Cancel", false).track_focus(&shell.confirm_focus).on_click(cx.listener(|this, _, _, cx| {
                                    cx.stop_propagation();
                                    if let Some(view) = this.lightbox.as_mut() {
                                        view.asking = None;
                                    }
                                    cx.notify();
                                })),
                                crate::controls::probe(
                                    danger_button("shot-note-discard", "Discard comment").on_click(cx.listener(|this, _, _, cx| {
                                        cx.stop_propagation();
                                        this.discard_shot_note(cx)
                                    })),
                                    || "shot note discard",
                                ),
                            )),
                        )
                    })
                    .when_some(view.note_place().filter(|_| view.notes > 0), |d, (_, _, place)| {
                        let count = if view.notes == 1 { "1 comment waits".to_string() } else { format!("{} comments wait", view.notes) };
                        d.child(
                            div()
                                .h(px(28.))
                                .px(px(theme::SPACE_12))
                                .flex()
                                .items_center()
                                .gap(px(theme::SPACE_8))
                                .rounded(px(theme::RADIUS_8))
                                .bg(alpha(theme::bg(), 0.9))
                                .border_1()
                                .border_color(theme::border_float())
                                .type_base()
                                .text_color(theme::body())
                                .child(icon(Glyph::Comment, theme::ICON_SM, theme::muted()))
                                .child(format!("{count} in {place}")),
                        )
                    }),
            )
            .when(noting && view.mark.is_some() && view.boxing.is_none(), |d| {
                let note_button = view.note_place().map(|(_, add, _)| add).unwrap_or("Add the comment\u{a0}\u{a0}⏎");
                let typed = !shell.shot_input.read(cx).content.trim().is_empty();
                // The same card a message to an agent is written in.
                // Above the pictures' names, which a comparison shows at the bottom of each pane.
                let bottom = if comparing { EDGE + 10. + 30. + theme::SPACE_8 } else { EDGE + 14. };
                d.child(
                    div()
                        .absolute()
                        .bottom(px(bottom))
                        .left(px((vw - 520.0).max(0.0) / 2.0))
                        .w(px(520.0f32.min(vw)))
                        .occlude()
                        .shadow(theme::shadow_float())
                        .rounded(px(theme::RADIUS_12))
                        .child(crate::pieces::note_box(
                            shell.shot_input.clone(),
                            typed,
                            "Write what should change in the box first.",
                            note_button,
                            cx.listener(|this, _: &gpui::ClickEvent, _, cx| this.send_shot_note(cx)),
                        )),
                )
            })
            .when(picking, |d| {
                // The other pictures, to choose the one this is compared with, three to a row. Only
                // the rows in view are built, so a task with hundreds of pictures opens as fast.
                let cell = ((pw - 2.0 * 16.0 - 2.0 * 12.0) / 3.0).max(120.0);
                let others = view.shots.len().saturating_sub(1);
                let rows = uniform_list(
                    "shot-picker",
                    others.div_ceil(3),
                    cx.processor(move |this: &mut Shell, range: std::ops::Range<usize>, _, cx| {
                        let Some(view) = this.lightbox.as_ref() else { return Vec::new() };
                        let at = view.at;
                        range
                            .map(|row| {
                                // The n-th other picture skips the one on screen.
                                let cells = (row * 3..(row * 3 + 3).min(others)).map(|n| n + usize::from(n >= at));
                                div().pb(px(theme::SPACE_12)).flex().gap(px(theme::SPACE_12)).children(cells.map(|i| {
                                    let shot = &view.shots[i];
                                    // A thumbnail, not the picture decoded whole: a task can hold a hundred.
                                    let modified = view.picked.get(shot.as_str()).copied().flatten();
                                    let shown = this.tile_picture(shot, modified);
                                    action(("pick-shot", i))
                                        .w(px(cell))
                                        .flex()
                                        .flex_col()
                                        .gap(px(theme::SPACE_6))
                                        .child(
                                            div()
                                                .w_full()
                                                .h(px(cell * 0.62))
                                                .rounded(px(theme::RADIUS_8))
                                                .overflow_hidden()
                                                .border_1()
                                                .border_color(theme::ring())
                                                .bg(theme::bg())
                                                .hover(|s| s.border_color(alpha(theme::cyan(), 0.7)))
                                                .map(|d| match shown {
                                                    Some(file) => d.child(gpui::img(file).size_full().object_fit(gpui::ObjectFit::Cover)),
                                                    None => {
                                                        d.flex().items_center().justify_center().child(icon(Glyph::Picture, theme::ICON_MD, theme::muted()))
                                                    }
                                                }),
                                        )
                                        .child(div().type_sm().text_color(theme::muted()).clipped_as(name_of(shot), shot.clone()))
                                        .on_click(cx.listener(move |this, _, _, cx| this.lightbox_pick(i, cx)))
                                }))
                            })
                            .collect::<Vec<_>>()
                    }),
                )
                .track_scroll(&view.picker)
                .reveals_uniform(&view.picker)
                .flex_1();
                d.child(
                    div()
                        .id("shot-picker-panel")
                        .absolute()
                        .left(px(EDGE + pw + GAP))
                        .top(px(BAR))
                        .w(px(pw))
                        .h(px(ph))
                        .rounded(px(theme::RADIUS_10))
                        .bg(theme::inset())
                        .border_1()
                        .border_color(theme::rule())
                        .p(px(theme::SPACE_16))
                        .flex()
                        .flex_col()
                        .gap(px(theme::SPACE_12))
                        .child(div().type_lg().font_weight(FontWeight::SEMIBOLD).text_color(theme::text()).child("Compare with"))
                        .child(
                            div()
                                .flex_1()
                                .min_h_0()
                                .relative()
                                .flex()
                                .flex_col()
                                .child(rows)
                                .child(shell.scroll("shot-picker").uniform_bar(&view.picker)),
                        ),
                )
            })
            .when(many && !comparing && !picking, |d| {
                let arrow = |id: &'static str, glyph: Glyph, by: isize, cx: &mut Context<Shell>| {
                    action(id)
                        .absolute()
                        .top(px(BAR + ph / 2.0 - 20.0))
                        .size(px(40.))
                        .occlude()
                        .flex()
                        .items_center()
                        .justify_center()
                        .rounded_full()
                        .bg(alpha(theme::bg(), 0.8))
                        .border_1()
                        .border_color(theme::border_float())
                        .hover(|s| s.bg(theme::raised()))
                        .child(icon(glyph, theme::ICON_LG, theme::text()))
                        .on_click(cx.listener(move |this, _, _, cx| this.lightbox_step(false, by, cx)))
                };
                d.child(arrow("lightbox-prev", Glyph::Left, -1, cx).left(px(EDGE + 12.)))
                    .child(arrow("lightbox-next", Glyph::Right, 1, cx).right(px(EDGE + 12.)))
            }),
    )
}

/// A file's tag that also says which part of the picture is meant: "area 212,120–428,240 of
/// before.png". The corners are in the picture's own pixels, left, top, right and bottom.
fn area_tag((l, t, r, b): (u32, u32, u32, u32), file: &str) -> String {
    format!("area {l},{t}–{r},{b} of {file}")
}

/// `area_tag` under a name no other file in the message has: a second "v1.png" is "v1-2.png".
fn free_area_tag(held: &[(String, String)], area: (u32, u32, u32, u32), file: &str, path: &str) -> String {
    let (stem, ext) = file.rsplit_once('.').map_or((file, String::new()), |(stem, ext)| (stem, format!(".{ext}")));
    std::iter::once(file.to_string())
        .chain((2..).map(|n| format!("{stem}-{n}{ext}")))
        .map(|file| area_tag(area, &file))
        .find(|name| !held.iter().any(|(taken, at)| taken == name && at != path))
        .unwrap_or_default()
}

impl Shell {
    /// Adds the comment on the box drawn on a screenshot to the message being written for the
    /// conversation the picture belongs to: the file, the box in the picture's pixels, and what
    /// was written. Nothing goes out until the message is sent, so several can be added.
    pub fn send_shot_note(&mut self, cx: &mut Context<Self>) {
        let note = self.shot_input.read(cx).text().trim().replace('\n', " ");
        let Some(view) = self.lightbox.as_ref() else { return };
        let (Some((fork, project, _)), Some((l, t, r, b)), Some(path)) =
            (view.about.clone(), view.marked(), view.shots.get(view.at).cloned())
        else {
            return;
        };
        // In a comparison the box is on both pictures.
        let beside = view.other.and_then(|o| view.shots.get(o).cloned());
        let task = view.task.clone();
        if note.is_empty() {
            return;
        }
        // The agent's box has the project at another place: the file is named from the
        // project folder, or from its `.agent` folder.
        let dir = self.project_path(&project).unwrap_or_default();
        let named = |path: &str| {
            let file = match (path.strip_prefix(&format!("{dir}/")), path.find("/.agent/")) {
                (Some(rest), _) if !dir.is_empty() => rest.to_string(),
                (_, Some(at)) => path[at + 1..].to_string(),
                _ => path.to_string(),
            };
            (file.rsplit('/').next().unwrap_or(&file).replace(['[', ']'], ""), file)
        };
        // The marked area, in the picture's own pixels, is part of the first file's tag, so the
        // message box shows one tag and the person's words.
        let files: Vec<(String, String, String)> = std::iter::once(path.clone())
            .chain(beside)
            .enumerate()
            .map(|(i, path)| {
                let (tag, file) = named(&path);
                // A fork's note is linked at once; the others get a free name below.
                (if i == 0 && fork { area_tag((l, t, r, b), &tag) } else { tag }, file, path)
            })
            .collect();
        // No task or fork named: the pictures are the project conversation's.
        let to_agent = !fork && view.about.as_ref().is_some_and(|a| a.2.is_empty());
        // From the Screens view the note goes to the Super agent of the task's project.
        if to_agent && task.is_some() && self.agent_open.as_deref() != Some(project.as_str()) {
            self.show_agent(&project, cx);
            // The project is gone: its warning stays, and no other project's message gets the note.
            if self.agent_open.as_deref() != Some(project.as_str()) {
                return;
            }
        }
        self.prune_tags(if to_agent { 1 } else { 0 }, cx);
        let (field, line) = if fork {
            (
                self.fork_input.clone(),
                format!("{}: {note}", files.iter().map(|(tag, file, _)| format!("[@{tag}]({file})")).collect::<Vec<_>>().join(" and ")),
            )
        } else {
            // Each file goes by one name in the message; one named like another gets a number.
            let held = if to_agent { &mut self.agent_files } else { &mut self.message_files };
            let tags: Vec<String> = files
                .iter()
                .enumerate()
                .map(|(i, (tag, _, path))| {
                    let name = if i == 0 { free_area_tag(held, (l, t, r, b), tag, path) } else { free_tag(held, tag, path) };
                    if !held.iter().any(|(taken, _)| *taken == name) {
                        held.push((name.clone(), path.clone()));
                    }
                    format!("[@{name}]")
                })
                .collect();
            (if to_agent { self.agent_input.clone() } else { self.thread_input.clone() }, format!("{}: {note}", tags.join(" and ")))
        };
        field.update(cx, |i, cx| {
            let held = i.text().trim_end().to_string();
            i.set_text(&if held.is_empty() { format!("{line}\n") } else { format!("{held}\n{line}\n") }, cx);
        });
        // The viewer stays open for the next box.
        self.shot_input.update(cx, |i, cx| i.set_text("", cx));
        // A line under the viewer's bar counts the comments added and says where they wait.
        if let Some(view) = self.lightbox.as_mut() {
            view.mark = None;
            view.boxing = None;
            view.notes += 1;
        }
        cx.notify();
    }

    /// A comment written in the viewer's box and not added yet: closing the viewer loses it.
    fn shot_note_typed(&self, cx: &Context<Self>) -> bool {
        self.lightbox.as_ref().is_some_and(|v| v.noting && !v.picking && v.mark.is_some())
            && !self.shot_input.read(cx).content.trim().is_empty()
    }

    /// Escape in the viewer closes its front layer (`Lightbox::dismiss`), and the viewer last.
    pub(crate) fn dismiss_lightbox(&mut self, cx: &mut Context<Self>) {
        let typed = self.shot_note_typed(cx);
        if self.lightbox.as_mut().is_some_and(|v| v.dismiss(typed)) {
            cx.notify();
        } else {
            self.close_lightbox(cx);
        }
    }

    /// The close button closes the viewer at once, unless a typed comment would be lost: then it asks.
    pub fn press_lightbox_close(&mut self, cx: &mut Context<Self>) {
        if self.shot_note_typed(cx) {
            if let Some(view) = self.lightbox.as_mut() {
                view.asking = Some(true);
            }
            cx.notify();
        } else {
            self.close_lightbox(cx);
        }
    }

    /// Discards the typed comment and its box, and closes the viewer when its close button asked.
    pub fn discard_shot_note(&mut self, cx: &mut Context<Self>) {
        self.shot_input.update(cx, |i, cx| i.set_text("", cx));
        // The field goes with its box: the keyboard does not go back into it.
        self.confirm_return = None;
        let close = self.lightbox.as_mut().and_then(|v| {
            v.mark = None;
            v.boxing = None;
            v.asking.take()
        });
        if close == Some(true) {
            self.close_lightbox(cx);
        }
        cx.notify();
    }

    /// An arrow while the box Return put on the picture still follows the keys: moves it, or
    /// with `size` its right and bottom edges. False when no such box is there.
    pub fn lightbox_box_step(&mut self, dx: f32, dy: f32, size: bool, cx: &mut Context<Self>) -> bool {
        let Some(view) = self.lightbox.as_mut().filter(|v| v.box_keyed()) else { return false };
        view.box_step(dx * BOX_STEP, dy * BOX_STEP, size);
        cx.notify();
        true
    }

    /// The viewer's keys that are no action of the window: Option with an arrow moves a picture
    /// larger than its pane, `[` and `]` move the divider, and Shift with an arrow sizes the box
    /// Return put there. Not while a text field has the keyboard. True when the key was used.
    /// Called for every key before the window hands it out, since the viewer holds no focus of
    /// its own and the keyboard may be on nothing.
    pub fn viewer_key(&mut self, key: &gpui::Keystroke, window: &Window, cx: &mut Context<Self>) -> bool {
        if self.lightbox.as_ref().is_none_or(|v| v.asking.is_some()) || crate::input::typing(window) {
            return false;
        }
        let m = key.modifiers;
        let (dx, dy) = match key.key.as_str() {
            "left" => (-1.0, 0.0),
            "right" => (1.0, 0.0),
            "up" => (0.0, -1.0),
            "down" => (0.0, 1.0),
            "[" | "]" if !m.modified() => {
                let by = if key.key == "[" { -SPLIT_STEP } else { SPLIT_STEP };
                let moved = self.lightbox.as_mut().is_some_and(|v| v.slide(by));
                if moved {
                    cx.notify();
                }
                return moved;
            }
            _ => return false,
        };
        if m.alt && !m.shift && !m.control && !m.platform {
            // The picture goes the way the arrow points, as a drag that way would move it.
            if let Some(view) = self.lightbox.as_mut() {
                view.move_by(dx * PAN_STEP, dy * PAN_STEP);
            }
            cx.notify();
            return true;
        }
        m.shift && !m.alt && !m.control && !m.platform && self.lightbox_box_step(dx, dy, true, cx)
    }

    pub fn lightbox_zoom(&mut self, by: f32, cx: &mut Context<Self>) {
        if let Some(view) = self.lightbox.as_mut() {
            view.zoom_at(by, (0.0, 0.0));
        }
        cx.notify();
    }

    pub fn lightbox_fit(&mut self, cx: &mut Context<Self>) {
        if let Some(view) = self.lightbox.as_mut() {
            view.fit();
        }
        cx.notify();
    }

    pub fn lightbox_actual(&mut self, window: &mut Window, cx: &mut Context<Self>) {
        if let Some(view) = self.lightbox.as_mut() {
            view.actual(window.scale_factor());
        }
        cx.notify();
    }

    pub fn lightbox_step(&mut self, right_side: bool, by: isize, cx: &mut Context<Self>) {
        if let Some(view) = self.lightbox.as_mut() {
            view.step(right_side, by);
        }
        self.lightbox_compared(cx);
    }

    pub fn lightbox_pick(&mut self, other: usize, cx: &mut Context<Self>) {
        if let Some(view) = self.lightbox.as_mut() {
            view.pick(other);
        }
        self.lightbox_compared(cx);
    }

    pub fn lightbox_change(&mut self, by: isize, window: &mut Window, cx: &mut Context<Self>) {
        let sf = window.scale_factor();
        if let Some(view) = self.lightbox.as_mut() {
            view.go_change(by, sf);
        }
        cx.notify();
    }

    pub fn lightbox_swipe(&mut self, on: bool, cx: &mut Context<Self>) {
        if let Some(view) = self.lightbox.as_mut() {
            view.set_swipe(on);
        }
        cx.notify();
    }

    pub fn lightbox_marks(&mut self, cx: &mut Context<Self>) {
        if let Some(view) = self.lightbox.as_mut() {
            view.marks = !view.marks;
            view.change = None;
        }
        self.lightbox_compared(cx);
    }
}

#[cfg(test)]
mod tests {
    #[test]
    fn discarding_a_typed_comment_names_it_by_its_first_words() {
        assert_eq!(super::discard_note_detail("the chip is cut off"), "Your comment “the chip is cut off” and its box are lost.");
        assert_eq!(
            super::discard_note_detail("The chip under the title is cut off on the right edge"),
            "Your comment “The chip under the title is…” and its box are lost."
        );
        assert_eq!(super::discard_note_detail("  \n"), "The box you drew is lost.");
    }

    use super::{Lightbox, NUMBER, change_at, number_spot};

    #[test]
    fn return_puts_a_box_the_arrows_move_and_size_inside_the_picture() {
        let mut view = Lightbox::new(vec!["a.png".into()], 0);
        view.sizes.borrow_mut().insert("a.png".into(), Some((400, 200)));
        // No conversation to comment to: Return puts no box.
        assert!(!view.key_box());
        view.about = Some((false, "p".into(), "t".into()));
        assert!(view.key_box() && view.box_keyed());
        assert_eq!(view.mark, Some((150., 75., 250., 125.)));
        // A second Return puts no second box.
        assert!(!view.key_box());
        view.box_step(-1000., 10., false);
        assert_eq!(view.mark, Some((0., 85., 100., 135.)));
        view.box_step(1000., -1000., true);
        assert_eq!(view.mark, Some((0., 85., 400., 93.)));
        // The divider moves only in a comparison in one pane.
        assert!(!view.slide(0.05));
        view.other = Some(0);
        view.swipe = true;
        view.split = 0.98;
        assert!(view.slide(0.05) && view.split == 1.0);
    }

    #[test]
    fn escape_closes_the_front_layer_first() {
        let mut view = Lightbox::new(vec!["/x/a.png".into(), "/x/b.png".into()], 0);
        view.compare();
        view.zoom = 2.0;
        view.noting = true;
        view.mark = Some((1., 1., 9., 9.));
        // A typed comment is asked about, and the question goes first.
        assert!(view.dismiss(true));
        assert_eq!((view.asking, view.mark.is_some()), (Some(false), true));
        assert!(view.dismiss(true));
        assert_eq!((view.asking, view.mark.is_some()), (None, true));
        // An empty box goes, then drawing, then the comparison, which also fits the picture.
        assert!(view.dismiss(false));
        assert_eq!((view.mark, view.noting), (None, true));
        assert!(view.dismiss(false));
        assert!(!view.noting && view.other.is_some());
        assert!(view.dismiss(false));
        assert_eq!((view.other, view.zoom), (None, 1.0));
        assert!(!view.dismiss(false), "only the viewer is left");
        view.zoom = 3.0;
        assert!(view.dismiss(false));
        assert_eq!(view.zoom, 1.0);
    }

    #[test]
    fn a_change_number_stays_in_its_pane_and_clear_of_the_other_number() {
        let pane = (400.0, 300.0);
        // Room above: the number sits on the box's top left corner.
        assert_eq!(number_spot((50.0, 100.0, 80.0, 40.0), 20.0, pane, None), (49.0, 100.0 - NUMBER - 3.0));
        // A box at the pane's top: below it, never cut by the top edge.
        let (_, y) = number_spot((50.0, 0.0, 80.0, 40.0), 20.0, pane, None);
        assert_eq!(y, 43.0);
        // A box filling the pane: inside it.
        assert_eq!(number_spot((-10.0, -10.0, 420.0, 320.0), 20.0, pane, None), (2.0, 2.0));
        // A box past the right edge: the number moves left into the pane.
        assert_eq!(number_spot((395.0, 100.0, 40.0, 40.0), 26.0, pane, None).0, 400.0 - 26.0 - 2.0);
        // Two close boxes: the second number goes where it does not touch the first.
        let first = number_spot((50.0, 100.0, 30.0, 20.0), 20.0, pane, None);
        for b in [(54.0, 102.0, 30.0, 20.0), (50.0, 100.0, 30.0, 20.0), (60.0, 0.0, 30.0, 300.0)] {
            let (x, y) = number_spot(b, 26.0, pane, Some((first.0, first.1, 20.0)));
            let apart = x + 26.0 <= first.0 || first.0 + 20.0 <= x || y + NUMBER <= first.1 || first.1 + NUMBER <= y;
            assert!(apart, "{b:?} put its number at {x},{y} over {first:?}");
            assert!(x >= 0.0 && x + 26.0 <= pane.0 && y >= 0.0 && y + NUMBER <= pane.1);
        }
    }

    #[test]
    fn a_click_finds_the_smallest_change_it_is_in_and_none_outside() {
        // A large change with a small one inside it, and one apart.
        let regions = [(0, 0, 200, 100), (40, 20, 30, 10), (300, 300, 20, 20)];
        assert_eq!(change_at(&regions, (50.0, 25.0), 0.0), Some(1));
        assert_eq!(change_at(&regions, (150.0, 80.0), 0.0), Some(0));
        assert_eq!(change_at(&regions, (310.0, 310.0), 0.0), Some(2));
        assert_eq!(change_at(&regions, (250.0, 250.0), 0.0), None);
        // The outline stands outside the change: a click on it counts, one past it does not.
        assert_eq!(change_at(&regions, (296.0, 310.0), 5.0), Some(2));
        assert_eq!(change_at(&regions, (294.0, 310.0), 5.0), None);
        assert_eq!(change_at(&[], (1.0, 1.0), 5.0), None);
    }

    #[test]
    fn a_comment_says_where_it_goes() {
        let mut view = Lightbox::new(vec!["/x/a.png".into()], 0);
        assert_eq!(view.note_place(), None);
        view.about = Some((true, "atlas-api".into(), "quota".into()));
        assert_eq!(view.note_place().map(|p| (p.0, p.2)), Some(("Add to the review", "the review")));
        view.about = Some((false, "atlas-api".into(), "2026-12-14-a".into()));
        assert_eq!(view.note_place().map(|p| p.0), Some("Add to the task’s message"));
        view.about = Some((false, "atlas-api".into(), String::new()));
        assert_eq!(view.note_place().map(|p| p.0), Some("Add to the Super Agent’s message"));
    }

    #[test]
    fn a_viewer_reads_only_the_sizes_of_the_pictures_it_shows() {
        let dir = std::env::temp_dir().join(format!("coop-gui-lightbox-{}", std::process::id()));
        std::fs::create_dir_all(&dir).unwrap();
        let shots: Vec<String> = (0..100).map(|n| dir.join(format!("v{n}.png")).to_string_lossy().into_owned()).collect();
        for shot in &shots {
            image::RgbaImage::new(30, 20).save(shot).unwrap();
        }
        let view = Lightbox::new(shots.clone(), 7);
        assert!(view.sizes.borrow().is_empty());
        assert_eq!(view.shown_size(), (30, 20));
        assert_eq!(view.sizes.borrow().len(), 1);
        std::fs::remove_dir_all(&dir).unwrap();
    }

    #[test]
    fn a_picture_drawn_again_is_measured_and_compared_again() {
        let dir = std::env::temp_dir().join(format!("coop-gui-lightbox-again-{}", std::process::id()));
        std::fs::create_dir_all(&dir).unwrap();
        let shots: Vec<String> = ["before.png", "after.png"].iter().map(|n| dir.join(n).to_string_lossy().into_owned()).collect();
        image::RgbaImage::new(30, 20).save(&shots[1]).unwrap();
        let mut view = Lightbox::new(shots.clone(), 1);
        assert_eq!(view.shown_size(), (30, 20));
        view.diff = Some(super::Diff { a: shots[0].clone(), b: shots[1].clone(), result: None });
        image::RgbaImage::new(50, 10).save(&shots[1]).unwrap();
        // A picture the comparison does not hold leaves it alone.
        assert!(!view.forget("/elsewhere.png") && view.diff.is_some());
        assert!(view.forget(&shots[1]) && view.diff.is_none());
        assert_eq!(view.shown_size(), (50, 10));
        std::fs::remove_dir_all(&dir).unwrap();
    }
}
