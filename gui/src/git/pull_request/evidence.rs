//! Screenshot paths in a review come from a writable fork. Decode only
//! regular files beneath that task and publish the same pixels we preview.
use super::Task;
use crate::model::shot_views;
use anyhow::{Result, ensure};
use crate::picture::{MAX_FILE, PUBLISHED_PIXELS};
use image::{ImageFormat, ImageReader, Pixel, Rgba, RgbaImage, imageops};
use rustix::fs::{Mode, OFlags, open, openat};
use std::fs::File;
use std::io::{Cursor, Read};
use std::os::unix::fs::MetadataExt;
use std::path::{Component, Path, PathBuf};

pub struct Picture {
    pub label: &'static str,
    pub stage: Option<String>,
    pub name: String,
    pub path: PathBuf,
    pub thumbnail: Option<PathBuf>,
}

pub struct Group {
    pub view: String,
    pub pictures: Vec<Picture>,
}

impl Group {
    pub fn caption(&self) -> String {
        self.view.replace(['-', '_'], " ")
    }

    pub fn comparison(&self) -> Option<&Picture> {
        self.pictures.get(2).filter(|p| p.label == "Comparison")
    }
}

#[derive(Default)]
pub struct Gallery {
    pub tasks: Vec<Vec<Group>>,
    pub count: usize,
    pub skipped: usize,
    bytes: u64,
    decoded: u64,
}

// The fork can replace any path component while we prepare a publication.
pub(super) fn open_file(root: &File, path: &Path) -> Result<File> {
    let mut parts = path.components().peekable();
    let mut file = root.try_clone()?;
    while let Some(part) = parts.next() {
        let Component::Normal(part) = part else { anyhow::bail!("Invalid file path") };
        let mut flags = OFlags::RDONLY | OFlags::CLOEXEC | OFlags::NOFOLLOW | OFlags::NONBLOCK;
        if parts.peek().is_some() {
            flags |= OFlags::DIRECTORY;
        }
        file = openat(file, part, flags, Mode::empty())?.into();
    }
    let meta = file.metadata()?;
    ensure!(meta.is_file() && meta.nlink() == 1, "Expected a regular file");
    Ok(file)
}

fn read(root: &File, task: &Path, name: &str, decoded: &mut u64) -> Result<RgbaImage> {
    ensure!(Path::new(name).is_relative() && name.split('/').count() <= 2, "Invalid screenshot name");
    let file = open_file(root, &task.join("screenshots").join(name))?;
    ensure!(file.metadata()?.len() <= MAX_FILE, "Unsupported screenshot");
    let mut bytes = Vec::new();
    file.take(MAX_FILE + 1).read_to_end(&mut bytes)?;
    ensure!(bytes.len() as u64 <= MAX_FILE, "Screenshot too large");
    // The check every picture the app decodes goes through, at the size a published one may have.
    let (format, w, h) = crate::picture::measure(bytes.len() as u64, Cursor::new(&bytes), PUBLISHED_PIXELS)?;
    // What a pull request page shows: an icon or a bitmap is drawn in the app only.
    ensure!(matches!(format, ImageFormat::Png | ImageFormat::Jpeg | ImageFormat::WebP | ImageFormat::Gif), "Unsupported screenshot");
    let reader = || ImageReader::with_format(Cursor::new(&bytes), format);
    *decoded += u64::from(w) * u64::from(h);
    ensure!(*decoded <= 256_000_000, "Screenshot has too many pixels");
    let mut pixels = reader().decode()?.into_rgba8();
    // Transparent RGB can contain pixels the person never sees. Composite
    // first so the comparison cannot make those pixels visible again.
    for pixel in pixels.pixels_mut() {
        let alpha = u16::from(pixel[3]);
        for c in &mut pixel.0[..3] {
            *c = ((u16::from(*c) * alpha + 255 * (255 - alpha)) / 255) as u8;
        }
        pixel[3] = 255;
    }
    Ok(pixels)
}

// Both panes share a scale and origin. Transparent padding makes a
// resize visible even when the added area has a solid background.
fn comparison(before: &RgbaImage, after: &RgbaImage) -> Option<RgbaImage> {
    let w = before.width().max(after.width());
    let h = before.height().max(after.height());
    let scale = (1600. / w as f64).min(2400. / h as f64).min(1.);
    let size = |v| ((v as f64 * scale).round() as u32).max(1);
    let (w, h) = (size(w), size(h));
    let pane = |src: &RgbaImage| {
        let mut pane = RgbaImage::new(w, h);
        if scale < 1. {
            let small = imageops::thumbnail(src, size(src.width()), size(src.height()));
            imageops::replace(&mut pane, &small, 0, 0);
        } else {
            imageops::replace(&mut pane, src, 0, 0);
        }
        pane
    };
    let (mut left, mut right) = (pane(before), pane(after));
    let diff = crate::shot_diff::compare(&left, &right).ok()?;
    for side in [&mut left, &mut right] {
        for (x, y, pixel) in side.enumerate_pixels_mut() {
            if pixel[3] == 0 {
                *pixel = Rgba([18, 21, 26, 255]);
            }
            pixel.blend(diff.mask.get_pixel(x / crate::shot_diff::CELL, y / crate::shot_diff::CELL));
        }
        for &(x, y, width, height) in diff.regions.iter().take(400) {
            outline(side, x, y, width, height);
        }
    }
    let mut pair = RgbaImage::from_pixel(w * 2 + 12, h, Rgba([30, 34, 41, 255]));
    imageops::replace(&mut pair, &left, 0, 0);
    imageops::replace(&mut pair, &right, i64::from(w + 12), 0);
    Some(pair)
}

fn outline(pane: &mut RgbaImage, x: u32, y: u32, width: u32, height: u32) {
    let (l, t) = (x.saturating_sub(7), y.saturating_sub(7));
    let (r, b) = ((x + width + 6).min(pane.width() - 1), (y + height + 6).min(pane.height() - 1));
    let radius = 8.min((r - l) / 2).min((b - t) / 2);
    // Trace only the border, including the four rounded corners.
    let color = Rgba([255, 46, 136, 210]);
    for y in t..=b {
        let dy = radius.saturating_sub((y - t).min(b - y));
        let inset = radius - (radius * radius - dy * dy).isqrt();
        let (start, end) = (l + inset, r - inset);
        if (y - t).min(b - y) < 2 || end - start < 4 {
            for x in start..=end {
                pane.get_pixel_mut(x, y).blend(&color);
            }
        } else {
            for x in [start, start + 1, end.saturating_sub(1), end] {
                pane.get_pixel_mut(x, y).blend(&color);
            }
        }
    }
}

impl Gallery {
    pub fn pictures(&self) -> impl Iterator<Item = &Picture> {
        self.tasks.iter().flatten().flat_map(|group| &group.pictures)
    }

    fn save(
        &mut self,
        folder: &Path,
        group: &mut Vec<Picture>,
        label: &'static str,
        source: Option<&str>,
        pixels: &RgbaImage,
    ) -> Result<()> {
        if self.count >= 150 || self.bytes > 100 << 20 {
            self.skipped += 1;
            return Ok(());
        }
        let name = format!("{:04}.png", self.count + 1);
        let path = folder.join(&name);
        pixels.save(&path)?;
        self.bytes += path.metadata()?.len();
        if self.bytes > 100 << 20 {
            self.skipped += 1;
            return Ok(());
        }
        // Only the originals appear as tiles. Keep the full comparison for the viewer and GitHub.
        let thumbnail = if source.is_none() {
            None
        } else if pixels.width() <= 760 && pixels.height() <= 440 {
            Some(path.clone())
        } else {
            let file = folder.join(format!("preview-{name}"));
            let scale = (760. / pixels.width() as f64).min(440. / pixels.height() as f64);
            let size = |v| ((v as f64 * scale).round() as u32).max(1);
            image::imageops::thumbnail(pixels, size(pixels.width()), size(pixels.height())).save(&file)?;
            Some(file)
        };
        let stage = source.and_then(crate::model::shot_label);
        self.count += 1;
        group.push(Picture { label, name, path, thumbnail, stage });
        Ok(())
    }

    pub fn build(workspace: &Path, tasks: &[Task], folder: &Path) -> Result<Self> {
        let mut gallery = Self::default();
        let root = File::from(open(workspace, OFlags::RDONLY | OFlags::DIRECTORY | OFlags::NOFOLLOW | OFlags::CLOEXEC, Mode::empty())?);
        for task in tasks {
            let mut groups = Vec::new();
            let relative = task.dir.strip_prefix(workspace).ok().filter(|p| {
                p.starts_with(".coop/task-executions")
                    && p.components().count() == 7
                    && p.file_name().is_some_and(|id| id == task.task_id.as_str())
                    && p.parent().is_some_and(|d| d.ends_with("tasks/99_done"))
            });
            let (views, single) = shot_views(&task.screenshots);
            let grouped = views.into_iter().map(|mut v| {
                let after = v.versions.pop();
                (v.what, v.before.or_else(|| v.versions.pop()), after)
            });
            for (view, before, after) in grouped.chain(single.into_iter().map(|name| (name.clone(), None, Some(name)))) {
                if gallery.count >= 150 || gallery.bytes > 100 << 20 || gallery.decoded >= 256_000_000 {
                    gallery.skipped += usize::from(before.is_some()) + usize::from(after.is_some());
                    continue;
                }
                let mut pictures = Vec::new();
                let mut load = |path: &str| {
                    let result = relative.and_then(|dir| read(&root, dir, path, &mut gallery.decoded).ok());
                    if result.is_none() {
                        gallery.skipped += 1;
                    }
                    result
                };
                let a = before.as_deref().and_then(&mut load);
                let b = after.as_deref().and_then(&mut load);
                if let Some(pixels) = &a {
                    gallery.save(folder, &mut pictures, "Before", before.as_deref(), pixels)?;
                }
                if let Some(pixels) = &b {
                    let label = if after.as_ref() == Some(&view) { "Screenshot" } else { "After" };
                    gallery.save(folder, &mut pictures, label, after.as_deref(), pixels)?;
                }
                if pictures.len() == 2
                    && gallery.count < 150
                    && let (Some(a), Some(b)) = (&a, &b)
                {
                    if let Some(diff) = comparison(a, b) {
                        gallery.save(folder, &mut pictures, "Comparison", None, &diff)?;
                    } else {
                        gallery.skipped += 1;
                    }
                }
                if !pictures.is_empty() {
                    groups.push(Group { view, pictures });
                }
            }
            gallery.tasks.push(groups);
        }
        Ok(gallery)
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn comparisons_mark_both_sides_and_keep_resized_edges() {
        let before = RgbaImage::from_pixel(128, 96, Rgba([100, 100, 100, 255]));
        let mut after = before.clone();
        after.put_pixel(48, 48, Rgba([240, 200, 140, 255]));
        let pair = comparison(&before, &after).unwrap();
        for x in [0, 140] {
            assert!(pair.get_pixel(x, 0)[0] < 100);
            assert!(pair.get_pixel(x + 49, 41)[0] > 200);
        }
        assert_eq!(pair.get_pixel(48, 48), before.get_pixel(48, 48));
        assert_eq!(pair.get_pixel(188, 48), after.get_pixel(48, 48));

        let thin = RgbaImage::from_pixel(1, 32, Rgba([12, 12, 12, 255]));
        let taller = RgbaImage::from_pixel(1, 64, Rgba([12, 12, 12, 255]));
        let pair = comparison(&thin, &taller).unwrap();
        assert_eq!(pair.dimensions(), (14, 64));
        assert!(pair.get_pixel(0, 50)[0] > 100);
        assert!(pair.get_pixel(13, 50)[0] > 100);
    }
}
