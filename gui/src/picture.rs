//! Pictures come from boxes: an agent names them in its text and writes them into the project
//! and its task folders. This is the one check made before the app decodes any of them.
use image::{ImageFormat, ImageReader};
use std::io::{BufRead, Seek};
use std::path::{Path, PathBuf};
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
    /// Not a PNG, JPEG, WebP or GIF, whatever its name says, or its header is cut short.
    Unreadable,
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
    let format = reader.format().filter(|f| matches!(f, ImageFormat::Png | ImageFormat::Jpeg | ImageFormat::WebP | ImageFormat::Gif));
    let format = format.ok_or(Refused::Unreadable)?;
    let (w, h) = reader.into_dimensions().map_err(|_| Refused::Unreadable)?;
    if w == 0 || h == 0 {
        return Err(Refused::Unreadable);
    }
    if u64::from(w) * u64::from(h) > max_pixels {
        return Err(Refused::TooLarge);
    }
    Ok((format, w, h))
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
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct Measured {
    pub size: (u32, u32),
    /// Width by height by frames.
    pub pixels: u64,
}

/// A file as it was when it was looked at: its date, its length, and what a box cannot put
/// back after changing it, its inode and the time the inode last changed. A file rewritten at the
/// same length with its date restored is another file by this.
#[derive(Clone, Copy, PartialEq, Eq)]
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

thread_local! {
    /// What `check` found for a file as it was then, so a tile drawn every frame reads its
    /// picture's header once.
    static CHECKED: std::cell::RefCell<std::collections::HashMap<PathBuf, (Seen, Result<Measured, Refused>)>> = Default::default();
    /// Whether a path was inside its folders when `check_in` last followed its links, and when
    /// that was: a frame asks for every picture it draws, and following the links of the path
    /// and of every folder each time is work done under the projects' lock.
    static INSIDE: std::cell::RefCell<std::collections::HashMap<PathBuf, (std::time::Instant, bool)>> = Default::default();
}

/// How long `check_in` trusts what it found about a path's folder.
const INSIDE_FOR: std::time::Duration = std::time::Duration::from_secs(1);

/// Whether the window may decode a picture a box wrote or an agent named, and its size in pixels
/// when it may: a regular file of at most `MAX_FILE` whose header names a kind the app draws and
/// whose frames together have at most `SHOWN_PIXELS`. Links are followed, as the decoder follows
/// them. The file is looked at on every call, so a picture that changed is measured again.
/// A picture the person chose is not held to this: see `Lightbox::own`.
pub fn check(path: &Path) -> Result<(u32, u32), Refused> {
    measured(path).map(|m| m.size)
}

/// `check`, with how many pixels decoding the picture makes.
pub fn measured(path: &Path) -> Result<Measured, Refused> {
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
        return known;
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
    found
}

/// Whether a path is inside one of `roots` by its text and still inside that one once every
/// symbolic link on the way is followed: what a file link is held to when it is clicked. `roots`
/// is asked for only when the answer of the last second is not at hand.
fn inside(path: &Path, roots: impl FnOnce() -> Vec<String>) -> bool {
    let now = std::time::Instant::now();
    if let Some(known) = INSIDE.with_borrow(|held| held.get(path).filter(|k| now.duration_since(k.0) < INSIDE_FOR).map(|k| k.1)) {
        return known;
    }
    let found = roots().iter().filter(|root| !root.is_empty() && path.starts_with(root)).any(|root| crate::markdown::stays_inside(path, Path::new(root)));
    INSIDE.with_borrow_mut(|held| {
        if held.len() >= 2048 {
            held.clear();
        }
        held.insert(path.to_path_buf(), (now, found));
    });
    found
}

/// `measured` for a picture an agent named: it must also be inside one of the folders the app
/// works in, links followed.
pub fn check_in(path: &Path, roots: impl FnOnce() -> Vec<String>) -> Result<Measured, Refused> {
    if !inside(path, roots) {
        return Err(if path.exists() { Refused::Outside } else { Refused::Missing });
    }
    measured(path)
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
