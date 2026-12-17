//! The lightbox and PR attachments highlight the same changes. Compare
//! decoded pixels so a PR never has to reopen an untrusted fork path.
use image::RgbaImage;

pub const CELL: u32 = 4;

pub struct Diff {
    pub mask: RgbaImage,
    pub regions: Vec<(u32, u32, u32, u32)>,
    pub area: (u32, u32),
    pub share: f32,
}

/// Compares two pictures and finds each change. Pixels are compared in cells of 4 by 4; a cell
/// differs when any of its pixels differs by more than a rendering's noise. Differing cells
/// within a few cells of each other form one change, so a changed word is one box, not a box per
/// letter.
pub fn compare(ia: &RgbaImage, ib: &RgbaImage) -> Result<Diff, String> {
    const NOISE: i16 = 24;
    /// How far apart, in cells, two differing cells still belong to one change.
    const REACH: i64 = 3;
    let (w, h) = (ia.width().min(ib.width()), ia.height().min(ib.height()));
    if w == 0 || h == 0 {
        return Err("One of the pictures is empty".into());
    }
    let (gw, gh) = (w.div_ceil(CELL), h.div_ceil(CELL));
    let mut cells = vec![false; (gw * gh) as usize];
    let mut differing = 0u64;
    let (ra, rb) = (ia.as_raw(), ib.as_raw());
    let (sa, sb) = (ia.width() as usize * 4, ib.width() as usize * 4);
    for y in 0..h as usize {
        let (row_a, row_b) = (&ra[y * sa..y * sa + w as usize * 4], &rb[y * sb..y * sb + w as usize * 4]);
        if row_a == row_b {
            continue;
        }
        for x in 0..w as usize {
            let (p, q) = (&row_a[x * 4..x * 4 + 4], &row_b[x * 4..x * 4 + 4]);
            if (0..4).any(|c| (p[c] as i16 - q[c] as i16).abs() > NOISE) {
                differing += 1;
                cells[(y as u32 / CELL * gw + x as u32 / CELL) as usize] = true;
            }
        }
    }
    // Group the differing cells: a flood fill that also steps over gaps of up to REACH cells.
    let mut seen = vec![false; cells.len()];
    let mut boxes: Vec<(u32, u32, u32, u32)> = Vec::new();
    let mut stack: Vec<(i64, i64)> = Vec::new();
    for start in 0..cells.len() {
        if !cells[start] || seen[start] {
            continue;
        }
        seen[start] = true;
        stack.push(((start as u32 % gw) as i64, (start as u32 / gw) as i64));
        let (mut x0, mut y0, mut x1, mut y1) = (i64::MAX, i64::MAX, 0i64, 0i64);
        while let Some((x, y)) = stack.pop() {
            (x0, y0, x1, y1) = (x0.min(x), y0.min(y), x1.max(x), y1.max(y));
            for ny in (y - REACH).max(0)..=(y + REACH).min(gh as i64 - 1) {
                for nx in (x - REACH).max(0)..=(x + REACH).min(gw as i64 - 1) {
                    let i = (ny as u32 * gw + nx as u32) as usize;
                    if cells[i] && !seen[i] {
                        seen[i] = true;
                        stack.push((nx, ny));
                    }
                }
            }
        }
        boxes.push((x0 as u32, y0 as u32, x1 as u32, y1 as u32));
    }
    // Boxes that overlap are one change too: a frame around a changed word is not a second one.
    // Bound the pairwise pass on highly fragmented images. Keep all
    // connected regions for navigation even when coalescing is skipped.
    while boxes.len() <= 400 {
        let mut merged = false;
        'pairs: for i in 0..boxes.len() {
            for j in i + 1..boxes.len() {
                let (p, q) = (boxes[i], boxes[j]);
                if p.0 <= q.2 + 1 && q.0 <= p.2 + 1 && p.1 <= q.3 + 1 && q.1 <= p.3 + 1 {
                    boxes[i] = (p.0.min(q.0), p.1.min(q.1), p.2.max(q.2), p.3.max(q.3));
                    boxes.swap_remove(j);
                    merged = true;
                    break 'pairs;
                }
            }
        }
        if !merged {
            break;
        }
    }
    boxes.sort_by_key(|b| (b.1, b.0));
    // Dark over what is the same, clear over each change and a little around it. It is drawn
    // stretched, which softens its edges.
    let mut mask = image::RgbaImage::from_pixel(gw, gh, image::Rgba([4, 6, 10, 115]));
    for (x0, y0, x1, y1) in &boxes {
        for y in y0.saturating_sub(2)..=(y1 + 2).min(gh - 1) {
            for x in x0.saturating_sub(2)..=(x1 + 2).min(gw - 1) {
                mask.put_pixel(x, y, image::Rgba([0, 0, 0, 0]));
            }
        }
    }
    let regions = boxes
        .iter()
        .map(|(x0, y0, x1, y1)| {
            (x0 * CELL, y0 * CELL, ((x1 - x0 + 1) * CELL).min(w - x0 * CELL), ((y1 - y0 + 1) * CELL).min(h - y0 * CELL))
        })
        .collect();
    Ok(Diff { mask, regions, area: (w, h), share: differing as f32 / (w as f32 * h as f32) })
}
