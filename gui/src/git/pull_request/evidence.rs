//! Screenshot paths in a review come from a writable fork. Decode only
//! regular files beneath that task and publish the same pixels we preview.
use super::Task;
use crate::model::shot_views;
use anyhow::{Result, ensure};
use image::{ImageFormat, ImageReader, Rgba, RgbaImage};
use rustix::fs::{Mode, OFlags, open, openat};
use std::fs::File;
use std::io::{Cursor, Read};
use std::os::unix::fs::MetadataExt;
use std::path::{Component, Path, PathBuf};

const MAX_FILE: u64 = 16 << 20;
const MAX_PIXELS: u64 = 16_000_000;

pub struct Picture {
    pub label: &'static str,
    pub name: String,
    pub thumbnail: PathBuf,
}

pub struct Group {
    pub view: String,
    pub pictures: Vec<Picture>,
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
    let format = image::guess_format(&bytes)?;
    ensure!(matches!(format, ImageFormat::Png | ImageFormat::Jpeg | ImageFormat::WebP | ImageFormat::Gif), "Unsupported image");
    let reader = || ImageReader::with_format(Cursor::new(&bytes), format);
    let (w, h) = reader().into_dimensions()?;
    ensure!(w > 0 && h > 0 && u64::from(w) * u64::from(h) <= MAX_PIXELS, "Screenshot too large");
    *decoded += u64::from(w) * u64::from(h);
    ensure!(*decoded <= 256_000_000, "Screenshot pixel budget exceeded");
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

// Mark changes over the result, including any area added or removed by a resize.
fn comparison(before: &RgbaImage, after: &RgbaImage) -> Option<RgbaImage> {
    let w = before.width().max(after.width());
    let h = before.height().max(after.height());
    if u64::from(w) * u64::from(h) > MAX_PIXELS {
        return None;
    }
    Some(RgbaImage::from_fn(w, h, |x, y| {
        let a = before.get_pixel_checked(x, y);
        let b = after.get_pixel_checked(x, y);
        let changed = match (a, b) {
            (Some(a), Some(b)) => a.0.iter().zip(b.0).any(|(&v, w)| v.abs_diff(w) > 24),
            (None, None) => return Rgba([0, 0, 0, 0]),
            _ => true,
        };
        let [r, g, b, alpha] = b.or(a).unwrap().0;
        if changed { Rgba([220 + r / 8, g / 3, 90 + b / 3, 255]) } else { Rgba([r / 2, g / 2, b / 2, alpha]) }
    }))
}

impl Gallery {
    pub fn pictures(&self) -> impl Iterator<Item = &Picture> {
        self.tasks.iter().flatten().flat_map(|group| &group.pictures)
    }

    fn save(&mut self, folder: &Path, group: &mut Vec<Picture>, label: &'static str, pixels: &RgbaImage) -> Result<()> {
        let name = format!("{:04}.png", self.count + 1);
        let path = folder.join(&name);
        pixels.save(&path)?;
        self.bytes += path.metadata()?.len();
        if self.bytes > 100 << 20 {
            self.skipped += 1;
            return Ok(());
        }
        let thumbnail = folder.join(format!("preview-{name}"));
        let scale = (480. / pixels.width() as f64).min(300. / pixels.height() as f64).min(1.);
        let size = |v| ((v as f64 * scale).round() as u32).max(1);
        image::imageops::thumbnail(pixels, size(pixels.width()), size(pixels.height())).save(&thumbnail)?;
        self.count += 1;
        group.push(Picture { label, name, thumbnail });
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
                    gallery.save(folder, &mut pictures, "Before", pixels)?;
                }
                if let Some(pixels) = &b {
                    let label = if after.as_ref() == Some(&view) { "Screenshot" } else { "After" };
                    gallery.save(folder, &mut pictures, label, pixels)?;
                }
                if let (Some(a), Some(b)) = (&a, &b) {
                    if let Some(diff) = comparison(a, b) {
                        gallery.save(folder, &mut pictures, "Comparison", &diff)?;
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
