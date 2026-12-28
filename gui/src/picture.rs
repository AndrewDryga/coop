//! Pictures come from boxes: an agent names them in its text and writes them into the project
//! and its task folders. This is the one check made before the app decodes any of them.
use image::{ImageFormat, ImageReader};
use std::io::{BufRead, Seek};
use std::path::{Path, PathBuf};
use std::sync::Arc;
use std::time::SystemTime;

/// The largest picture file the app reads.
pub const MAX_FILE: u64 = 16 << 20;
/// The most pixels of a picture that is published with a pull request.
pub const PUBLISHED_PIXELS: u64 = 16_000_000;
/// The most pixels of a picture the window draws: a decoded one takes four bytes a pixel. Twice
/// what is published, because a screenshot of a whole long page is over 16 megapixels. A moving
/// picture counts every frame: GPUI decodes each one as a whole canvas.
pub const SHOWN_PIXELS: u64 = 32_000_000;
/// The most pixels the pictures of one message may have together. A message can name any number
/// of pictures, and each is small on disk.
pub const MESSAGE_PIXELS: u64 = 256_000_000;

/// Why a picture is not decoded.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Refused {
    Missing,
    /// A folder, a pipe or a device: nothing a picture is read from.
    NotAFile,
    /// It is not in a folder the app works in once its links are followed.
    Outside,
    TooLarge,
    /// The pictures before it in the same message used up `MESSAGE_PIXELS`.
    TooMany,
    /// Not a PNG, JPEG, WebP, GIF, ICO or BMP, whatever its name says, or its header is cut short.
    Unreadable,
    /// The file at the path is not the one that was checked. The next frame checks the new one.
    Changed,
}

impl Refused {
    /// What the window says in place of the picture.
    pub fn reason(self) -> &'static str {
        match self {
            Refused::Missing => "Picture not found",
            Refused::NotAFile => "Not a picture file",
            Refused::Outside => "Picture outside the project folder",
            Refused::TooLarge => "Picture too large to show",
            Refused::TooMany => "Too many pictures to show",
            Refused::Unreadable => "Picture could not be read",
            Refused::Changed => "Picture changed while it was read",
        }
    }
}

impl std::fmt::Display for Refused {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.write_str(self.reason())
    }
}

impl std::error::Error for Refused {}

/// A picture's kind and size, read from its first bytes only. Refused before anything is
/// decoded: a file over `MAX_FILE`, a kind the app does not draw, and a header that claims no
/// pixels or more than `max_pixels`.
pub fn measure(len: u64, bytes: impl BufRead + Seek, max_pixels: u64) -> Result<(ImageFormat, u32, u32), Refused> {
    if len > MAX_FILE {
        return Err(Refused::TooLarge);
    }
    let reader = ImageReader::new(bytes).with_guessed_format().map_err(|_| Refused::Unreadable)?;
    let format = reader.format().filter(|f| drawn_as(*f).is_some()).ok_or(Refused::Unreadable)?;
    let (w, h) = reader.into_dimensions().map_err(|_| Refused::Unreadable)?;
    if w == 0 || h == 0 {
        return Err(Refused::Unreadable);
    }
    if u64::from(w) * u64::from(h) > max_pixels {
        return Err(Refused::TooLarge);
    }
    Ok((format, w, h))
}

/// The kinds of picture the app draws, as GPUI names them. An ICO file is drawn as the largest
/// of the pictures it holds.
fn drawn_as(format: ImageFormat) -> Option<gpui::ImageFormat> {
    match format {
        ImageFormat::Png => Some(gpui::ImageFormat::Png),
        ImageFormat::Jpeg => Some(gpui::ImageFormat::Jpeg),
        ImageFormat::WebP => Some(gpui::ImageFormat::Webp),
        ImageFormat::Gif => Some(gpui::ImageFormat::Gif),
        ImageFormat::Ico => Some(gpui::ImageFormat::Ico),
        ImageFormat::Bmp => Some(gpui::ImageFormat::Bmp),
        _ => None,
    }
}

/// How many frames GPUI decodes from a picture: every image of a GIF and every frame of an
/// animated WebP, each as a whole canvas of RGBA. A PNG or a JPEG is one (GPUI 0.3 reads only the
/// first image of an animated PNG). Counted from the file's own block headers, with nothing
/// decoded; a file cut short counts what it holds up to there.
fn frames(format: ImageFormat, bytes: &mut (impl BufRead + Seek)) -> u64 {
    use std::io::SeekFrom;
    let take = |bytes: &mut dyn ReadSeek, n: usize| -> Option<Vec<u8>> {
        let mut held = vec![0; n];
        bytes.read_exact(&mut held).ok().map(|_| held)
    };
    let counted = match format {
        ImageFormat::Gif => (|| {
            let mut count = 0u64;
            bytes.seek(SeekFrom::Start(0)).ok()?;
            let head = take(bytes, 13)?;
            // The colors every image shares follow the header.
            let table = |flags: u8| if flags & 0x80 != 0 { 3i64 << ((flags & 7) + 1) } else { 0 };
            bytes.seek(SeekFrom::Current(table(head[10]))).ok()?;
            // Data comes in blocks of up to 255 bytes, each led by its length, ended by a zero.
            let skip_blocks = |bytes: &mut dyn ReadSeek| -> Option<()> {
                loop {
                    let mut len = [0u8];
                    bytes.read_exact(&mut len).ok()?;
                    if len[0] == 0 {
                        return Some(());
                    }
                    bytes.seek(SeekFrom::Current(i64::from(len[0]))).ok()?;
                }
            };
            loop {
                let Some(kind) = take(bytes, 1) else { return Some(count) };
                match kind[0] {
                    // An image: its place and size, its own colors, the code size, its data.
                    0x2c => {
                        count += 1;
                        let Some(place) = take(bytes, 9) else { return Some(count) };
                        if bytes.seek(SeekFrom::Current(table(place[8]) + 1)).is_err() || skip_blocks(bytes).is_none() {
                            return Some(count);
                        }
                    }
                    // An extension: its label, then blocks.
                    0x21 => {
                        if take(bytes, 1).is_none() || skip_blocks(bytes).is_none() {
                            return Some(count);
                        }
                    }
                    _ => return Some(count),
                }
            }
        })(),
        ImageFormat::WebP => (|| {
            let mut count = 0u64;
            bytes.seek(SeekFrom::Start(12)).ok()?;
            // Chunks: four letters, a length, the data, padded to an even length.
            while let Some(head) = take(bytes, 8) {
                if &head[..4] == b"ANMF" {
                    count += 1;
                }
                let len = i64::from(u32::from_le_bytes([head[4], head[5], head[6], head[7]]));
                if bytes.seek(SeekFrom::Current(len + (len & 1))).is_err() {
                    break;
                }
            }
            Some(count)
        })(),
        _ => Some(1),
    };
    counted.unwrap_or(1).max(1)
}

/// `Read + Seek` as one object, for the block readers above.
trait ReadSeek: std::io::Read + Seek {}
impl<T: std::io::Read + Seek> ReadSeek for T {}

/// A picture the window may decode: its size, and how many pixels decoding it makes.
#[derive(Clone, Copy, Debug, PartialEq, Eq, Hash)]
pub struct Measured {
    pub size: (u32, u32),
    /// Width by height by frames.
    pub pixels: u64,
}

/// A file as it was when it was looked at: its date, its length, and what a box cannot put
/// back after changing it, its inode and the time the inode last changed. A file rewritten at the
/// same length with its date restored is another file by this.
#[derive(Clone, Copy, PartialEq, Eq, Hash)]
struct Seen {
    modified: Option<SystemTime>,
    len: u64,
    inode: (u64, u64),
    changed: (i64, i64),
}

impl Seen {
    fn of(meta: &std::fs::Metadata) -> Seen {
        use std::os::unix::fs::MetadataExt;
        Seen { modified: meta.modified().ok(), len: meta.len(), inode: (meta.dev(), meta.ino()), changed: (meta.ctime(), meta.ctime_nsec()) }
    }
}

/// What GPUI is asked to decode: a path, and the file that was checked there. The file is opened
/// one time, off the window's thread, and only the checked file is decoded: see `read_checked`.
/// GPUI keeps the decoded picture under all of this, so a file that changed is another picture.
#[derive(Clone, PartialEq, Eq, Hash)]
pub struct Shown {
    path: PathBuf,
    seen: Seen,
    measured: Measured,
    /// The folder the opened file must be in, as the system names an open one.
    root: Option<PathBuf>,
}

/// A picture the window may draw. It draws `source`, never the path alone, so a file put in the
/// checked one's place before the decoder opens it is not decoded.
#[derive(Clone)]
pub struct Picture {
    pub measured: Measured,
    shown: Shown,
}

impl Picture {
    /// What an `img` draws. GPUI reads and decodes the file once, off the window's thread.
    pub fn source(&self) -> gpui::ImageSource {
        let shown = self.shown.clone();
        gpui::ImageSource::Custom(Arc::new(move |window, cx| window.use_asset::<Decode>(&shown, cx)))
    }

    /// The decoded picture, or why it did not decode. None while it is read; asking starts that.
    pub fn decoded(&self, cx: &mut gpui::App) -> Option<Result<Arc<gpui::RenderImage>, gpui::ImageCacheError>> {
        cx.fetch_asset::<Decode>(&self.shown)
    }

    /// Whether GPUI was handed the picture to decode. Only looks; for a build with GPUI's test support.
    #[cfg(feature = "shots")]
    pub fn handed(&self, cx: &gpui::App) -> bool {
        cx.has_asset::<Decode>(&self.shown)
    }
}

/// Reads and decodes a checked picture on GPUI's background threads: what GPUI does for a path,
/// held to the file that was checked.
pub enum Decode {}

impl gpui::Asset for Decode {
    type Source = Shown;
    type Output = Result<Arc<gpui::RenderImage>, gpui::ImageCacheError>;

    fn load(source: Self::Source, cx: &mut gpui::App) -> impl Future<Output = Self::Output> + Send + 'static {
        let renderer = cx.svg_renderer();
        async move {
            let image = read_shown(&source).map_err(|why| gpui::ImageCacheError::from(anyhow::Error::new(why)))?;
            image.to_image_data(renderer).map_err(Into::into)
        }
    }
}

/// Where an open file or folder is, as the system names it: the path of what was opened, with
/// no link in it, whatever the path it was opened by leads to now. None when the system does
/// not say.
fn place(file: &std::fs::File) -> Option<PathBuf> {
    #[cfg(target_vendor = "apple")]
    {
        use std::os::unix::ffi::OsStringExt;
        rustix::fs::getpath(file).ok().map(|path| PathBuf::from(std::ffi::OsString::from_vec(path.into_bytes())))
    }
    #[cfg(not(target_vendor = "apple"))]
    {
        use std::os::fd::AsRawFd;
        std::fs::read_link(format!("/proc/self/fd/{}", file.as_raw_fd())).ok()
    }
}

/// A picture file read once: what it measures, its kind and its bytes. The file is opened one
/// time and everything is asked of that handle and of the bytes read from it: a regular file of
/// at most `MAX_FILE`, whose header names a kind the app draws and whose frames together have
/// at most `most` pixels. A pipe put in its place cannot hold the reader.
///
/// `seen` is the file the window checked: another file at the path now is refused, not decoded.
/// `root` is the folder the opened file must be in. The system names an open file by one of its
/// names. When that name is outside `root` and the file has several names (hard links), the
/// path is followed once more: the file is taken when the path still leads into `root` and to
/// this same file. When the system gives no name, the folder check made before stands alone.
fn read_checked(path: &Path, seen: Option<Seen>, root: Option<&Path>, most: u64) -> Result<(Measured, ImageFormat, Vec<u8>), Refused> {
    use rustix::fs::{Mode, OFlags};
    use std::io::Read;
    use std::os::unix::fs::MetadataExt;
    let file: std::fs::File = rustix::fs::open(path, OFlags::RDONLY | OFlags::CLOEXEC | OFlags::NONBLOCK, Mode::empty()).map_err(|_| Refused::Missing)?.into();
    let meta = file.metadata().map_err(|_| Refused::Missing)?;
    if !meta.is_file() {
        return Err(Refused::NotAFile);
    }
    if seen.is_some_and(|seen| seen != Seen::of(&meta)) {
        return Err(Refused::Changed);
    }
    if meta.len() > MAX_FILE {
        return Err(Refused::TooLarge);
    }
    if let (Some(root), Some(real)) = (root, place(&file))
        && !real.starts_with(root)
    {
        let same = |at: PathBuf| at.starts_with(root) && std::fs::metadata(&at).is_ok_and(|m| (m.dev(), m.ino()) == (meta.dev(), meta.ino()));
        if meta.nlink() < 2 || !std::fs::canonicalize(path).is_ok_and(same) {
            return Err(Refused::Outside);
        }
    }
    // The file can grow after it was measured, so the read is held to the limit too.
    let mut bytes = Vec::with_capacity(meta.len() as usize);
    (&file).take(MAX_FILE + 1).read_to_end(&mut bytes).map_err(|_| Refused::Unreadable)?;
    let mut cursor = std::io::Cursor::new(&bytes);
    let (format, w, h) = measure(bytes.len() as u64, &mut cursor, SHOWN_PIXELS.min(most))?;
    let pixels = (u64::from(w) * u64::from(h)).saturating_mul(frames(format, &mut cursor));
    if pixels > SHOWN_PIXELS.min(most) {
        return Err(Refused::TooLarge);
    }
    Ok((Measured { size: (w, h), pixels }, format, bytes))
}

/// The checked picture's file, read once, for GPUI to decode. It may have no more pixels than
/// were counted against its message.
fn read_shown(shown: &Shown) -> Result<gpui::Image, Refused> {
    let (_, format, bytes) = read_checked(&shown.path, Some(shown.seen), shown.root.as_deref(), shown.measured.pixels)?;
    Ok(gpui::Image::from_bytes(drawn_as(format).ok_or(Refused::Unreadable)?, bytes))
}

/// A picture a box wrote, read once and checked as it was read: for work off the window's thread.
pub fn read(path: &Path) -> Result<(Measured, Vec<u8>), Refused> {
    read_checked(path, None, None, SHOWN_PIXELS).map(|(measured, _, bytes)| (measured, bytes))
}

/// Keeps a picture that is no file in the project, such as an earlier version read from Git,
/// as a file of the app's own, so the window and the viewer draw it as they draw any picture
/// file. The bytes are measured first, as a file a box wrote is: a kind the app draws, within
/// `SHOWN_PIXELS`. The file is named by what it holds, in `folder` (the cache the daily sweep
/// empties), and ends with `name`'s last part after `before-` or `after-`, which the viewer
/// reads as the sides of a pair.
pub fn keep(folder: &Path, bytes: &[u8], name: &str, earlier: bool) -> Result<PathBuf, Refused> {
    use sha2::{Digest, Sha256};
    use std::io::Write;
    let mut cursor = std::io::Cursor::new(bytes);
    let (format, w, h) = measure(bytes.len() as u64, &mut cursor, SHOWN_PIXELS)?;
    if (u64::from(w) * u64::from(h)).saturating_mul(frames(format, &mut cursor)) > SHOWN_PIXELS {
        return Err(Refused::TooLarge);
    }
    // The name is shown in the viewer: only plain characters of it are kept.
    let last = name.rsplit('/').next().unwrap_or(name);
    let plain: String = last.chars().filter(|c| c.is_alphanumeric() || matches!(c, '.' | '-' | '_' | ' ')).take(80).collect();
    let sum: [u8; 32] = Sha256::digest(bytes).into();
    // The whole sum: a file found there under this name and length is taken for these bytes.
    let held = folder.join(sum.iter().map(|b| format!("{b:02x}")).collect::<String>());
    let file = held.join(format!("{}-{}", if earlier { "before" } else { "after" }, plain.trim_start_matches('.')));
    let there = || std::fs::symlink_metadata(&file).is_ok_and(|m| m.is_file() && m.len() == bytes.len() as u64);
    if there() {
        return Ok(file);
    }
    // Two versions with the same bytes can be kept at once: each writes a part of its own.
    static NEXT: std::sync::atomic::AtomicUsize = std::sync::atomic::AtomicUsize::new(0);
    let part = held.join(format!(".part-{}-{}", std::process::id(), NEXT.fetch_add(1, std::sync::atomic::Ordering::Relaxed)));
    let write = || -> std::io::Result<()> {
        std::fs::create_dir_all(&held)?;
        let _ = std::fs::remove_file(&part);
        std::fs::OpenOptions::new().write(true).create_new(true).open(&part)?.write_all(bytes)?;
        std::fs::rename(&part, &file)
    };
    let written = write();
    if written.is_err() {
        let _ = std::fs::remove_file(&part);
    }
    if written.is_ok() || there() { Ok(file) } else { Err(Refused::Unreadable) }
}

/// A path and the folder it is held to: what `Shown` is besides the file.
type Drawn = (PathBuf, Option<PathBuf>);

thread_local! {
    /// What `check` found for a file as it was then, so a tile drawn every frame reads its
    /// picture's header once.
    static CHECKED: std::cell::RefCell<std::collections::HashMap<PathBuf, (Seen, Result<Measured, Refused>)>> = Default::default();
    /// The folder a path was inside when `picture_in` last followed its links, and when that
    /// was: a frame asks for every picture it draws, and following the links of the path and of
    /// every folder each time is work done under the projects' lock. No folder: it was outside.
    /// A folder the system gave no name for holds the opened file to nothing more.
    static INSIDE: std::cell::RefCell<std::collections::HashMap<PathBuf, (std::time::Instant, Option<Option<PathBuf>>)>> = Default::default();
    /// What the window last asked GPUI to draw for each path, and the ones the file has changed
    /// under since: GPUI still holds what it decoded of those.
    static DRAWN: std::cell::RefCell<(std::collections::HashMap<Drawn, Shown>, Vec<Shown>)> = Default::default();
}

/// How long `picture_in` trusts what it found about a path's folder.
const INSIDE_FOR: std::time::Duration = std::time::Duration::from_secs(1);

/// Whether the window may decode a picture a box wrote or an agent named, and its size in pixels
/// when it may: a regular file of at most `MAX_FILE` whose header names a kind the app draws and
/// whose frames together have at most `SHOWN_PIXELS`. Links are followed, as the decoder follows
/// them. Only the file's header is read. The file is looked at on every call, so a picture that
/// changed is measured again.
/// A picture the person chose is not held to this: see `Lightbox::own`.
pub fn check(path: &Path) -> Result<(u32, u32), Refused> {
    measured(path).map(|m| m.size)
}

/// `check`, with how many pixels decoding the picture makes.
pub fn measured(path: &Path) -> Result<Measured, Refused> {
    looked(path).map(|(_, m)| m)
}

/// `measured`, with the file it was found for.
fn looked(path: &Path) -> Result<(Seen, Measured), Refused> {
    use rustix::fs::{Mode, OFlags};
    let meta = std::fs::metadata(path).map_err(|_| Refused::Missing)?;
    if !meta.is_file() {
        return Err(Refused::NotAFile);
    }
    if meta.len() > MAX_FILE {
        return Err(Refused::TooLarge);
    }
    let seen = Seen::of(&meta);
    if let Some(known) = CHECKED.with_borrow(|held| held.get(path).filter(|k| k.0 == seen).map(|k| k.1)) {
        return known.map(|m| (seen, m));
    }
    // The file may have been replaced since it was looked at: what was opened is looked at
    // again, and a pipe put in its place cannot hold the window.
    let read = || {
        let file: std::fs::File = rustix::fs::open(path, OFlags::RDONLY | OFlags::CLOEXEC | OFlags::NONBLOCK, Mode::empty()).map_err(|_| Refused::Missing)?.into();
        let meta = file.metadata().map_err(|_| Refused::Missing)?;
        if !meta.is_file() {
            return Err(Refused::NotAFile);
        }
        let mut bytes = std::io::BufReader::new(file);
        let (format, w, h) = measure(meta.len(), &mut bytes, SHOWN_PIXELS)?;
        let pixels = (u64::from(w) * u64::from(h)).saturating_mul(frames(format, &mut bytes));
        if pixels > SHOWN_PIXELS {
            return Err(Refused::TooLarge);
        }
        Ok(Measured { size: (w, h), pixels })
    };
    let found = read();
    CHECKED.with_borrow_mut(|held| {
        // A window open for days draws many pictures: the record starts over, it never grows on.
        if held.len() >= 2048 {
            held.clear();
        }
        held.insert(path.to_path_buf(), (seen, found));
    });
    found.map(|m| (seen, m))
}

/// The picture at a path for the window to draw, held to `root` when one is given. When the
/// file at the path is not the one last drawn from it, GPUI is told to let go of that one.
fn shown(path: &Path, root: Option<PathBuf>) -> Result<Picture, Refused> {
    let (seen, measured) = looked(path)?;
    let shown = Shown { path: path.to_path_buf(), seen, measured, root };
    DRAWN.with_borrow_mut(|(drawn, retired)| {
        let key = (shown.path.clone(), shown.root.clone());
        if drawn.get(&key) != Some(&shown) {
            if drawn.len() >= 2048 {
                drawn.clear();
            }
            retired.extend(drawn.insert(key, shown.clone()));
        }
    });
    Ok(Picture { measured, shown })
}

/// `measured`, with what the window draws: see `Shown`.
pub fn picture(path: &Path) -> Result<Picture, Refused> {
    shown(path, None)
}

/// Lets GPUI drop what it decoded of pictures whose file has changed since. Once a frame. Only
/// the picture of that path and that file goes: another path with the same bytes keeps its own.
pub fn drop_retired(cx: &mut gpui::App) {
    for old in DRAWN.with_borrow_mut(|(_, retired)| std::mem::take(retired)) {
        cx.remove_asset::<Decode>(&old);
    }
}

/// Whether a path is inside one of `roots` by its text and still inside that one once every
/// symbolic link on the way is followed: what a file link is held to when it is clicked. With
/// it, the folder as the system names an open one, when it does. `roots` is asked for only when
/// the answer of the last second is not at hand.
fn inside(path: &Path, roots: impl FnOnce() -> Vec<String>) -> Option<Option<PathBuf>> {
    let now = std::time::Instant::now();
    if let Some(known) = INSIDE.with_borrow(|held| held.get(path).filter(|k| now.duration_since(k.0) < INSIDE_FOR).map(|k| k.1.clone())) {
        return known;
    }
    let roots = roots();
    let root = roots.iter().filter(|root| !root.is_empty() && path.starts_with(root)).find(|root| crate::markdown::stays_inside(path, Path::new(root)));
    let found = root.map(|root| std::fs::File::open(root).ok().and_then(|folder| place(&folder)));
    INSIDE.with_borrow_mut(|held| {
        if held.len() >= 2048 {
            held.clear();
        }
        held.insert(path.to_path_buf(), (now, found.clone()));
    });
    found
}

/// `picture` for one an agent named: it must also be inside one of the folders the app works
/// in, links followed. The file the decoder opens is held to that folder too, not only the
/// path: a link changed after the folder was looked at leads to a file that is somewhere else,
/// and that file is not decoded.
pub fn picture_in(path: &Path, roots: impl FnOnce() -> Vec<String>) -> Result<Picture, Refused> {
    let Some(root) = inside(path, roots) else { return Err(if path.exists() { Refused::Outside } else { Refused::Missing }) };
    shown(path, root)
}

/// `measured` for a picture an agent named, as `picture_in`.
#[cfg(test)]
pub fn check_in(path: &Path, roots: impl FnOnce() -> Vec<String>) -> Result<Measured, Refused> {
    picture_in(path, roots).map(|p| p.measured)
}

/// Takes a picture's pixels out of what its message may still show (`MESSAGE_PIXELS` at the
/// message's start). Why the picture is not shown, or nothing when it is.
pub fn within(left: &mut u64, picture: Result<Measured, Refused>) -> Option<Refused> {
    match picture {
        Ok(m) if m.pixels > *left => Some(Refused::TooMany),
        Ok(m) => {
            *left -= m.pixels;
            None
        }
        Err(why) => Some(why),
    }
}

/// For a test: forgets what `check_in` found, as a second's wait does.
#[cfg(test)]
fn forget_inside() {
    INSIDE.with_borrow_mut(|held| held.clear());
}

#[cfg(test)]
mod tests {
    use super::*;

    fn scratch(name: &str) -> PathBuf {
        let root = std::env::temp_dir().join(format!("coop-gui-picture-{name}-{}", std::process::id()));
        let _ = std::fs::remove_dir_all(&root);
        std::fs::create_dir_all(&root).unwrap();
        // The temporary folder is itself a link on a Mac.
        root.canonicalize().unwrap()
    }

    fn png(w: u32, h: u32) -> Vec<u8> {
        let mut bytes = std::io::Cursor::new(Vec::new());
        image::RgbaImage::from_pixel(w, h, image::Rgba([200, 30, 30, 255])).write_to(&mut bytes, ImageFormat::Png).unwrap();
        bytes.into_inner()
    }

    /// A PNG whose header claims `w` by `h`, with the header's check sum right, as a crafted
    /// file has it: a reader that trusts the header would make room for that many pixels.
    fn claims(w: u32, h: u32) -> Vec<u8> {
        let mut bytes = png(4, 4);
        bytes[16..20].copy_from_slice(&w.to_be_bytes());
        bytes[20..24].copy_from_slice(&h.to_be_bytes());
        // CRC-32 of the chunk's name and data, bytes 12 to 29.
        let mut sum = !0u32;
        for byte in &bytes[12..29] {
            sum ^= u32::from(*byte);
            for _ in 0..8 {
                sum = (sum >> 1) ^ (0xedb8_8320 & (!(sum & 1)).wrapping_add(1));
            }
        }
        bytes[29..33].copy_from_slice(&(!sum).to_be_bytes());
        bytes
    }

    #[test]
    fn a_picture_is_measured_before_it_is_decoded() {
        let root = scratch("corpus");
        let put = |name: &str, bytes: &[u8]| {
            let path = root.join(name);
            std::fs::write(&path, bytes).unwrap();
            path
        };
        let good = png(40, 30);
        assert_eq!(check(&put("good.png", &good)), Ok((40, 30)));
        // Cut inside its header: nothing says how large it is.
        assert_eq!(check(&put("cut.png", &good[..20])), Err(Refused::Unreadable));
        // Cut after its header: its size is known and small, and decoding it fails with no harm.
        assert_eq!(check(&put("cut-late.png", &good[..good.len() - 12])), Ok((40, 30)));
        // The header alone claims 3.6 gigapixels: decoding would ask for 14 GB.
        assert_eq!(check(&put("claims.png", &claims(60_000, 60_000))), Err(Refused::TooLarge));
        assert_eq!(check(&put("empty-size.png", &claims(0, 10))), Err(Refused::Unreadable));
        // A real header, then 17 MiB.
        let mut long = good.clone();
        long.resize(17 << 20, 0);
        assert_eq!(check(&put("long.png", &long)), Err(Refused::TooLarge));
        assert_eq!(check(&put("words.png", b"#!/bin/sh\necho not a picture\n")), Err(Refused::Unreadable));
        assert_eq!(check(&put("page.png", b"<svg xmlns='http://www.w3.org/2000/svg'/>")), Err(Refused::Unreadable));
        // An icon and a bitmap are known by their content, and held to the same limits.
        let coded = |format| {
            let mut bytes = std::io::Cursor::new(Vec::new());
            image::RgbaImage::from_pixel(32, 16, image::Rgba([200, 30, 30, 255])).write_to(&mut bytes, format).unwrap();
            bytes.into_inner()
        };
        let (icon, bitmap) = (coded(ImageFormat::Ico), coded(ImageFormat::Bmp));
        assert_eq!(check(&put("favicon.ico", &icon)), Ok((32, 16)));
        assert_eq!(check(&put("old.bmp", &bitmap)), Ok((32, 16)));
        assert!(read_shown(&shown(&root.join("favicon.ico"), None).unwrap().shown).is_ok_and(|image| image.format() == gpui::ImageFormat::Ico));
        assert!(read_shown(&shown(&root.join("old.bmp"), None).unwrap().shown).is_ok_and(|image| image.format() == gpui::ImageFormat::Bmp));
        // A bitmap's header claims its size in bytes 18 to 25.
        let mut claims_bmp = bitmap.clone();
        claims_bmp[18..22].copy_from_slice(&60_000u32.to_le_bytes());
        claims_bmp[22..26].copy_from_slice(&60_000u32.to_le_bytes());
        assert_eq!(check(&put("claims.bmp", &claims_bmp)), Err(Refused::TooLarge));
        assert_eq!(check(&put("cut.ico", &icon[..12])), Err(Refused::Unreadable));
        // An earlier version from Git is measured the same way before it is kept, under a name
        // made of plain characters only.
        let kept = keep(&root.join("old"), &good, "docs/../we\u{202e}ird:name.png", true).unwrap();
        assert_eq!(kept.file_name().unwrap().to_str(), Some("before-weirdname.png"));
        assert_eq!(check(&kept), Ok((40, 30)));
        let later = keep(&root.join("old"), &good, "other.png", false).unwrap();
        assert_eq!((later.parent(), later.file_name().unwrap().to_str()), (kept.parent(), Some("after-other.png")));
        assert_eq!(kept.parent().unwrap().file_name().unwrap().len(), 64);
        // The same bytes kept from many places at once all end with the whole file.
        let folder = root.join("old");
        let all: Vec<_> = (0..8).map(|_| std::thread::spawn({ let (folder, good) = (folder.clone(), good.clone()); move || keep(&folder, &good, "same.png", true) })).collect();
        for one in all {
            assert_eq!(std::fs::read(one.join().unwrap().unwrap()).unwrap(), good);
        }
        assert!(std::fs::read_dir(kept.parent().unwrap()).unwrap().flatten().all(|e| !e.file_name().to_string_lossy().starts_with(".part")));
        assert_eq!(keep(&root.join("old"), &claims(60_000, 60_000), "a.png", true), Err(Refused::TooLarge));
        assert_eq!(keep(&root.join("old"), b"not a picture", "a.png", true), Err(Refused::Unreadable));
        assert_eq!(keep(&root.join("old"), &gif(4000, 4000, 3), "a.gif", true), Err(Refused::TooLarge));
        assert_eq!(check(&root.join("none.png")), Err(Refused::Missing));
        std::fs::create_dir(root.join("folder.png")).unwrap();
        assert_eq!(check(&root.join("folder.png")), Err(Refused::NotAFile));
        // A pipe is never opened for reading: the window would wait on it.
        let pipe = root.join("pipe.png");
        let named = std::ffi::CString::new(pipe.to_string_lossy().as_bytes()).unwrap();
        assert_eq!(unsafe { libc::mkfifo(named.as_ptr(), 0o600) }, 0);
        assert_eq!(check(&pipe), Err(Refused::NotAFile));
        // A whole long page is shown, though it is too large to publish.
        let tall = claims(1440, 14_483);
        assert_eq!(check(&put("tall.png", &tall)), Ok((1440, 14_483)));
        assert_eq!(measure(tall.len() as u64, std::io::Cursor::new(&tall), PUBLISHED_PIXELS), Err(Refused::TooLarge));
        assert_eq!(check(&put("wide.png", &claims(8000, 4001))), Err(Refused::TooLarge));
        let _ = std::fs::remove_dir_all(&root);
    }

    /// A GIF of `frames` images of one pixel each on a canvas of `w` by `h`: a few bytes a frame
    /// on disk, a whole canvas of RGBA each once GPUI has decoded it.
    fn gif(w: u16, h: u16, frames: usize) -> Vec<u8> {
        let mut bytes = b"GIF89a".to_vec();
        bytes.extend(w.to_le_bytes());
        bytes.extend(h.to_le_bytes());
        // Two shared colors, then the colors.
        bytes.extend([0x80, 0, 0, 0, 0, 0, 255, 255, 255]);
        // What makes it loop: an extension, which is no frame.
        bytes.extend([0x21, 0xff, 11]);
        bytes.extend(b"NETSCAPE2.0");
        bytes.extend([3, 1, 0, 0, 0]);
        for _ in 0..frames {
            bytes.extend([0x21, 0xf9, 4, 0, 2, 0, 0, 0]);
            bytes.extend([0x2c, 0, 0, 0, 0, 1, 0, 1, 0, 0, 2, 2, 0x4c, 0x01, 0]);
        }
        bytes.push(0x3b);
        bytes
    }

    /// An animated WebP on a canvas of `w` by `h` with `frames` frames, each a real picture of
    /// one pixel.
    fn webp(w: u32, h: u32, frames: usize) -> Vec<u8> {
        // A still WebP of one pixel: its picture chunk follows the twelve bytes of the file's head.
        let mut still = std::io::Cursor::new(Vec::new());
        image::RgbaImage::from_pixel(1, 1, image::Rgba([9, 9, 9, 255])).write_to(&mut still, ImageFormat::WebP).unwrap();
        let pixel = &still.get_ref()[12..];
        let mut body = b"WEBPVP8X".to_vec();
        body.extend(10u32.to_le_bytes());
        body.extend([0x02, 0, 0, 0]);
        body.extend(&(w - 1).to_le_bytes()[..3]);
        body.extend(&(h - 1).to_le_bytes()[..3]);
        body.extend(b"ANIM");
        body.extend(6u32.to_le_bytes());
        body.extend([0; 6]);
        for _ in 0..frames {
            body.extend(b"ANMF");
            body.extend((16 + pixel.len() as u32).to_le_bytes());
            // Its place, its size less one, how long it shows, how it is laid over the last.
            body.extend([0; 16]);
            body.extend(pixel);
        }
        let mut bytes = b"RIFF".to_vec();
        bytes.extend((body.len() as u32).to_le_bytes());
        bytes.extend(body);
        bytes
    }

    #[test]
    fn a_moving_picture_counts_every_frame() {
        let root = scratch("frames");
        let put = |name: &str, bytes: &[u8]| {
            let path = root.join(name);
            std::fs::write(&path, bytes).unwrap();
            path
        };
        // An ordinary small animation plays: 200 frames of 100 by 100 are 2 megapixels.
        assert_eq!(measured(&put("small.gif", &gif(100, 100, 200))), Ok(Measured { size: (100, 100), pixels: 2_000_000 }));
        // The decoder agrees on the count: it makes a whole canvas for each frame.
        let decoded = image::AnimationDecoder::into_frames(image::codecs::gif::GifDecoder::new(std::io::Cursor::new(gif(100, 100, 7))).unwrap());
        assert_eq!(decoded.filter_map(Result::ok).map(|f| f.buffer().dimensions()).collect::<Vec<_>>(), vec![(100, 100); 7]);
        // A canvas of 16 megapixels passes as one picture, and as two frames. Three thousand
        // frames of it are 48 gigapixels in a file of 70 KB.
        assert_eq!(measured(&put("one.gif", &gif(4000, 4000, 1))).map(|m| m.pixels), Ok(16_000_000));
        assert_eq!(measured(&put("two.gif", &gif(4000, 4000, 2))).map(|m| m.pixels), Ok(32_000_000));
        assert_eq!(measured(&put("three.gif", &gif(4000, 4000, 3))), Err(Refused::TooLarge));
        let bomb = gif(4000, 4000, 3000);
        assert!(bomb.len() < 80_000);
        assert_eq!(measured(&put("bomb.gif", &bomb)), Err(Refused::TooLarge));
        // Cut in the middle of a frame, it counts the frames up to there.
        assert_eq!(measured(&put("cut.gif", &bomb[..bomb.len() / 2])), Err(Refused::TooLarge));
        assert_eq!(measured(&put("cut-small.gif", &gif(100, 100, 9)[..120])).map(|m| m.size), Ok((100, 100)));
        // An animated WebP the same way.
        assert_eq!(measured(&put("small.webp", &webp(100, 100, 50))), Ok(Measured { size: (100, 100), pixels: 500_000 }));
        assert_eq!(measured(&put("bomb.webp", &webp(4000, 4000, 3))), Err(Refused::TooLarge));
        let moving = image::codecs::webp::WebPDecoder::new(std::io::Cursor::new(webp(100, 100, 5))).unwrap();
        assert!(moving.has_animation());
        assert_eq!(image::AnimationDecoder::into_frames(moving).filter_map(Result::ok).map(|f| f.buffer().dimensions()).collect::<Vec<_>>(), vec![(100, 100); 5]);
        // A still picture is one frame.
        assert_eq!(measured(&put("still.png", &png(40, 30))), Ok(Measured { size: (40, 30), pixels: 1200 }));
        let _ = std::fs::remove_dir_all(&root);
    }

    #[test]
    fn the_pictures_of_one_message_share_a_budget() {
        let big = Ok(Measured { size: (8000, 4000), pixels: 32_000_000 });
        let mut left = MESSAGE_PIXELS;
        // Forty pictures of 32 megapixels would decode to 5 GB: the first eight are shown.
        let shown: Vec<Option<Refused>> = (0..40).map(|_| within(&mut left, big)).collect();
        assert!(shown[..8].iter().all(Option::is_none) && shown[8..].iter().all(|why| *why == Some(Refused::TooMany)), "{shown:?}");
        assert_eq!(Refused::TooMany.reason(), "Too many pictures to show");
        // A small one after them still fits what is left, and a refused one takes nothing.
        let mut left = 1_000_000;
        assert_eq!(within(&mut left, Err(Refused::Outside)), Some(Refused::Outside));
        assert_eq!(within(&mut left, big), Some(Refused::TooMany));
        assert_eq!(within(&mut left, Ok(Measured { size: (100, 100), pixels: 10_000 })), None);
        assert_eq!(left, 990_000);
    }

    #[test]
    fn a_picture_rewritten_at_its_length_and_date_is_measured_again() {
        let root = scratch("forged");
        let path = root.join("shot.png");
        let (good, bad) = (claims(40, 30), claims(60_000, 60_000));
        assert_eq!(good.len(), bad.len());
        std::fs::write(&path, &good).unwrap();
        let date = std::fs::metadata(&path).unwrap().modified().unwrap();
        assert_eq!(check(&path), Ok((40, 30)));
        // A box rewrites the file in place and puts its date back.
        std::fs::write(&path, &bad).unwrap();
        std::fs::File::options().write(true).open(&path).unwrap().set_modified(date).unwrap();
        let meta = std::fs::metadata(&path).unwrap();
        assert_eq!((meta.modified().unwrap(), meta.len()), (date, good.len() as u64));
        assert_eq!(check(&path), Err(Refused::TooLarge));
        let _ = std::fs::remove_dir_all(&root);
    }

    #[test]
    fn a_changed_picture_is_measured_again() {
        let root = scratch("changed");
        let path = root.join("shot.png");
        std::fs::write(&path, png(40, 30)).unwrap();
        assert_eq!(check(&path), Ok((40, 30)));
        std::fs::write(&path, claims(60_000, 60_000)).unwrap();
        assert_eq!(check(&path), Err(Refused::TooLarge));
        std::fs::write(&path, png(20, 10)).unwrap();
        assert_eq!(check(&path), Ok((20, 10)));
        let _ = std::fs::remove_dir_all(&root);
    }

    fn solid(w: u32, h: u32, color: [u8; 4]) -> Vec<u8> {
        let mut bytes = std::io::Cursor::new(Vec::new());
        image::RgbaImage::from_pixel(w, h, image::Rgba(color)).write_to(&mut bytes, ImageFormat::Png).unwrap();
        bytes.into_inner()
    }

    #[test]
    fn a_picture_swapped_after_its_check_is_not_what_is_decoded() {
        let root = scratch("swapped");
        let path = root.join("shot.png");
        let (red, blue) = (solid(40, 30, [200, 30, 30, 255]), solid(20, 10, [30, 30, 200, 255]));
        std::fs::write(&path, &red).unwrap();
        // The check: the window hands GPUI this, and GPUI reads the file later, off its thread.
        let checked = picture(&path).unwrap();
        assert_eq!(checked.measured.size, (40, 30));
        // Read with nothing changed, the bytes decoded are the file's.
        let image = read_shown(&checked.shown).unwrap();
        assert_eq!((image.bytes(), image::load_from_memory(image.bytes()).unwrap().to_rgba8().get_pixel(0, 0).0), (&red[..], [200, 30, 30, 255]));
        // A box swaps the file before the decoder opens it: another picture, one whose header
        // claims 3.6 gigapixels, the same bytes as a new file, a link to a file outside. None is
        // read as the checked picture, and nothing of the swapped file is decoded.
        for swap in [blue.clone(), claims(60_000, 60_000)] {
            std::fs::write(&path, &swap).unwrap();
            assert_eq!(read_shown(&checked.shown).err(), Some(Refused::Changed));
        }
        std::fs::remove_file(&path).unwrap();
        std::fs::write(root.join("new.png"), &red).unwrap();
        std::fs::rename(root.join("new.png"), &path).unwrap();
        assert_eq!(read_shown(&checked.shown).err(), Some(Refused::Changed));
        std::fs::remove_file(&path).unwrap();
        std::os::unix::fs::symlink("/etc/hosts", &path).unwrap();
        assert_eq!(read_shown(&checked.shown).err(), Some(Refused::Changed));
        // The next frame checks what is there now, and asks GPUI for that.
        assert_eq!(picture(&path).err(), Some(Refused::Unreadable));
        std::fs::remove_file(&path).unwrap();
        std::fs::write(&path, &blue).unwrap();
        let again = picture(&path).unwrap();
        assert!(again.shown != checked.shown);
        assert_eq!((again.measured.size, read_shown(&again.shown).unwrap().bytes()), ((20, 10), &blue[..]));
        // GPUI is told to let go of the picture it replaced, and of no other.
        assert!(DRAWN.with_borrow(|(_, retired)| retired.contains(&checked.shown) && !retired.contains(&again.shown)));
        // A picture may not decode to more pixels than were counted for it.
        let counted = Shown { measured: Measured { size: (20, 10), pixels: 100 }, ..again.shown.clone() };
        assert_eq!(read_shown(&counted).err(), Some(Refused::TooLarge));
        // Read for one use, as the comparison does: the bytes measured are the bytes returned.
        let (measured, bytes) = read(&path).unwrap();
        assert_eq!((measured.size, &bytes[..]), ((20, 10), &blue[..]));
        let _ = std::fs::remove_dir_all(&root);
    }

    #[test]
    fn two_paths_with_the_same_bytes_are_two_pictures() {
        let root = scratch("siblings");
        let (before, after) = (root.join("before.png"), root.join("v1.png"));
        std::fs::write(&before, png(40, 30)).unwrap();
        std::fs::write(&after, png(40, 30)).unwrap();
        let (a, b) = (picture(&before).unwrap(), picture(&after).unwrap());
        assert!(a.shown != b.shown);
        // One is drawn again: only its own decoded picture is let go.
        std::fs::write(&after, png(20, 10)).unwrap();
        let _ = picture(&after).unwrap();
        assert!(DRAWN.with_borrow(|(_, retired)| retired.contains(&b.shown) && !retired.contains(&a.shown)));
        // Asked for again unchanged, a picture is the same one to GPUI: nothing is read again.
        assert!(picture(&before).unwrap().shown == a.shown);
        let _ = std::fs::remove_dir_all(&root);
    }

    #[test]
    fn a_link_moved_after_the_folder_was_checked_is_not_decoded() {
        let root = scratch("moved");
        let (project, other) = (root.join("project"), root.join("other"));
        std::fs::create_dir_all(project.join("shots")).unwrap();
        std::fs::create_dir_all(&other).unwrap();
        std::fs::write(project.join("shots/in.png"), png(8, 8)).unwrap();
        std::fs::write(other.join("secret.png"), png(9, 9)).unwrap();
        let link = project.join("shown.png");
        std::os::unix::fs::symlink(project.join("shots/in.png"), &link).unwrap();
        let roots = vec![project.to_string_lossy().to_string()];
        let first = picture_in(&link, || roots.clone()).unwrap();
        assert_eq!(read_shown(&first.shown).map(|i| i.bytes().len()).ok(), Some(png(8, 8).len()));
        // Within the second the folder check is trusted for, the link is pointed outside. The
        // window asks GPUI for the file now at the path, held to the folder: the file that is
        // opened is somewhere else, and is not decoded.
        std::fs::remove_file(&link).unwrap();
        std::os::unix::fs::symlink(other.join("secret.png"), &link).unwrap();
        let moved = picture_in(&link, || panic!("asked for the folders again")).unwrap();
        assert_eq!(read_shown(&moved.shown).err(), Some(Refused::Outside));
        // The same for a folder on the way.
        let inner = project.join("shots/in.png");
        let _ = picture_in(&inner, || roots.clone()).unwrap();
        std::fs::rename(project.join("shots"), project.join("was")).unwrap();
        std::os::unix::fs::symlink(&other, project.join("shots")).unwrap();
        std::fs::write(other.join("in.png"), png(9, 9)).unwrap();
        let moved = picture_in(&inner, || panic!("asked for the folders again")).unwrap();
        assert_eq!(read_shown(&moved.shown).err(), Some(Refused::Outside));
        // A file of the project that has another name elsewhere (a hard link) is the project's
        // own under whichever name the system gives: the path still leads to it, inside.
        std::fs::write(project.join("linked.png"), png(8, 8)).unwrap();
        std::fs::hard_link(project.join("linked.png"), other.join("alias.png")).unwrap();
        let linked = picture_in(&project.join("linked.png"), || roots.clone()).unwrap();
        assert!(read_shown(&linked.shown).is_ok());
        // With no folder to hold it to (the system named none), the folder check stands alone.
        assert!(read_shown(&Shown { root: None, ..linked.shown.clone() }).is_ok());
        let _ = std::fs::remove_dir_all(&root);
    }

    /// Times what a frame asks of the window's thread for a folder of pictures, one after
    /// another: `COOP_PICTURE_TIMING=<folder> cargo test --locked timing -- --ignored --nocapture`.
    #[test]
    #[ignore]
    fn timing_of_a_first_frame() {
        let Ok(folder) = std::env::var("COOP_PICTURE_TIMING") else { return };
        let mut paths: Vec<PathBuf> = std::fs::read_dir(&folder).unwrap().filter_map(|e| e.ok().map(|e| e.path())).collect();
        paths.sort();
        let timed = |what: &str, each: &dyn Fn(&Path) -> bool| {
            let begun = std::time::Instant::now();
            let passed = paths.iter().filter(|p| each(p)).count();
            println!("{what}: {} pictures, {passed} pass, {:.1} ms", paths.len(), begun.elapsed().as_secs_f64() * 1000.0);
        };
        timed("first frame, check", &|p| check(p).is_ok());
        timed("first frame, picture", &|p| picture(p).is_ok());
        timed("second frame, check and picture", &|p| check(p).is_ok() && picture(p).is_ok());
        timed("off the window's thread, read and hash", &|p| picture(p).is_ok_and(|p| read_shown(&p.shown).is_ok()));
    }

    #[test]
    fn a_picture_an_agent_names_stays_in_the_conversation_s_folders() {
        let root = scratch("roots");
        let (project, other) = (root.join("project"), root.join("other"));
        std::fs::create_dir_all(project.join("shots")).unwrap();
        std::fs::create_dir_all(&other).unwrap();
        std::fs::write(project.join("shots/in.png"), png(8, 8)).unwrap();
        std::fs::write(other.join("secret.png"), png(8, 8)).unwrap();
        std::os::unix::fs::symlink(other.join("secret.png"), project.join("shots/link.png")).unwrap();
        std::os::unix::fs::symlink(&other, project.join("away")).unwrap();
        std::os::unix::fs::symlink(project.join("shots/in.png"), project.join("near.png")).unwrap();
        let roots = vec![String::new(), project.to_string_lossy().to_string()];
        let seen = |path: PathBuf| check_in(&path, || roots.clone()).map(|m| m.size);
        assert_eq!(seen(project.join("shots/in.png")), Ok((8, 8)));
        // A link that stays in the folder is the project's own picture.
        assert_eq!(seen(project.join("near.png")), Ok((8, 8)));
        assert_eq!(seen(other.join("secret.png")), Err(Refused::Outside));
        assert_eq!(seen(project.join("shots/link.png")), Err(Refused::Outside));
        assert_eq!(seen(project.join("away/secret.png")), Err(Refused::Outside));
        assert_eq!(seen(project.join("shots/../../other/secret.png")), Err(Refused::Outside));
        assert_eq!(seen(project.join("shots/none.png")), Err(Refused::Missing));
        // With no folder to hold it to, nothing an agent names is shown.
        forget_inside();
        assert_eq!(check_in(&project.join("shots/in.png"), Vec::new), Err(Refused::Outside));
        // What was found is kept for a moment, so a frame does not follow every link again.
        assert_eq!(check_in(&project.join("shots/in.png"), || panic!("asked for the folders again")), Err(Refused::Outside));
        forget_inside();
        assert_eq!(seen(project.join("shots/in.png")), Ok((8, 8)));
        let _ = std::fs::remove_dir_all(&root);
    }
}
