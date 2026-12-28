//! A changed SVG is shown for review as a PNG the app renders itself. An SVG in a project is
//! written by a box: it can name files to load, ask for a huge canvas, and nest its parts so
//! that drawing it never ends. So it is rendered with every outside reference refused, to a
//! bounded size, in a process of its own that is stopped after a few seconds.
use crate::picture::Refused;
use std::path::Path;
use std::time::Duration;

/// The largest SVG file the app renders.
pub const MAX_FILE: usize = 1 << 20;
/// The rendered picture's longer side, in pixels: a small icon is enlarged to the first so it can
/// be judged, and nothing is rendered larger than the second.
const LONG_SIDE: (f32, f32) = (256., 1024.);
// RGBA plus one filter byte per row. The PNG encoder falls back to stored deflate
// blocks (five bytes per 65535), with zlib framing and one IHDR, IDAT and IEND.
const RAW: u64 = (4 * LONG_SIDE.1 as u64 + 1) * LONG_SIDE.1 as u64;
const MAX_PNG: u64 = RAW + RAW.div_ceil(65535) * 5 + 6 + 57;
const MEMORY: u64 = 192 << 20;
/// The most pixels a picture embedded in the SVG as data may have.
const EMBEDDED_PIXELS: u64 = 4_000_000;
/// How long the rendering process may take.
const TIME: Duration = Duration::from_secs(5);
/// The word that makes the app render one SVG and exit: see `child`.
pub const FLAG: &str = "--render-svg";

/// A rendered SVG: its PNG, and the size the SVG itself declares, rounded to whole units.
pub struct Rendered {
    pub png: Vec<u8>,
    pub declared: (u32, u32),
}

fn options() -> resvg::usvg::Options<'static> {
    use resvg::usvg;
    let mut options = usvg::Options {
        image_href_resolver: usvg::ImageHrefResolver {
            resolve_data: Box::new(|_, data, _| {
                let (format, ..) = crate::picture::measure(data.len() as u64, std::io::Cursor::new(&data[..]), EMBEDDED_PIXELS).ok()?;
                match format {
                    image::ImageFormat::Png => Some(usvg::ImageKind::PNG(data)),
                    image::ImageFormat::Jpeg => Some(usvg::ImageKind::JPEG(data)),
                    image::ImageFormat::Gif => Some(usvg::ImageKind::GIF(data)),
                    image::ImageFormat::WebP => Some(usvg::ImageKind::WEBP(data)),
                    _ => None,
                }
            }),
            resolve_string: Box::new(|_, _| None),
        },
        ..Default::default()
    };
    options.fontdb_mut().load_system_fonts();
    options
}

/// Renders an SVG in this process. Only `child` and the tests call it: anything else goes
/// through `render_apart`, which survives an SVG made to hang or crash the renderer.
///
/// No file is opened for the SVG: a reference to a path is dropped, a compressed SVG is refused,
/// and a picture embedded as data is taken only when `picture::measure` passes it. Text is set
/// in system fonts.
fn render(bytes: &[u8], options: &resvg::usvg::Options) -> Result<Rendered, Refused> {
    use resvg::{tiny_skia, usvg};
    if bytes.len() > MAX_FILE {
        return Err(Refused::TooLarge);
    }
    // Text only: usvg would otherwise unpack a compressed file of any size.
    let text = std::str::from_utf8(bytes).map_err(|_| Refused::Unreadable)?;
    let tree = usvg::Tree::from_str(text, options).map_err(|_| Refused::Unreadable)?;
    let (w, h) = (tree.size().width(), tree.size().height());
    let long = w.max(h);
    if !(long.is_finite() && long > 0.) {
        return Err(Refused::Unreadable);
    }
    let scale = if long < LONG_SIDE.0 { LONG_SIDE.0 / long } else { (LONG_SIDE.1 / long).min(1.) };
    let side = |v: f32| ((v * scale).ceil() as u32).clamp(1, LONG_SIDE.1 as u32);
    let mut pixmap = tiny_skia::Pixmap::new(side(w), side(h)).ok_or(Refused::Unreadable)?;
    resvg::render(&tree, tiny_skia::Transform::from_scale(scale, scale), &mut pixmap.as_mut());
    // The renderer's colors are multiplied by their alpha; a PNG's are not.
    let mut plain = image::RgbaImage::new(pixmap.width(), pixmap.height());
    for (to, from) in plain.pixels_mut().zip(pixmap.pixels()) {
        let c = from.demultiply();
        *to = image::Rgba([c.red(), c.green(), c.blue(), c.alpha()]);
    }
    let mut png = std::io::Cursor::new(Vec::new());
    plain.write_to(&mut png, image::ImageFormat::Png).map_err(|_| Refused::Unreadable)?;
    let whole = |v: f32| v.round().clamp(1., u32::MAX as f32) as u32;
    Ok(Rendered { png: png.into_inner(), declared: (whole(w), whole(h)) })
}

/// Limit growth before handling any project bytes. Darwin already maps the shared
/// cache into a large address space, so an absolute 192 MiB limit would fail.
fn limit_memory() -> bool {
    #[cfg(target_os = "macos")]
    let baseline = {
        let mut info = std::mem::MaybeUninit::<libc::proc_taskinfo>::uninit();
        let size = size_of::<libc::proc_taskinfo>() as i32;
        // SAFETY: proc_pidinfo initializes exactly one task info record on success.
        unsafe {
            if libc::proc_pidinfo(libc::getpid(), libc::PROC_PIDTASKINFO, 0, info.as_mut_ptr().cast(), size) != size {
                return false;
            }
            info.assume_init().pti_virtual_size
        }
    };
    #[cfg(not(target_os = "macos"))]
    let baseline = 0;
    let max = baseline + MEMORY;
    let limit = libc::rlimit { rlim_cur: max, rlim_max: max };
    // SAFETY: the limit is initialized and only this disposable process is affected.
    unsafe { libc::setrlimit(libc::RLIMIT_AS, &limit) == 0 }
}

#[cfg(target_os = "macos")]
fn sandbox() -> bool {
    unsafe extern "C" {
        fn sandbox_init(profile: *const libc::c_char, flags: u64, error: *mut *mut libc::c_char) -> libc::c_int;
        fn sandbox_free_error(error: *mut libc::c_char);
    }
    // fontdb reopens a font when laying out text. No project or home access.
    let profile = cr#"(version 1)
            (deny default)
            (allow file-read* (subpath "/System/Library/Fonts") (subpath "/Library/Fonts"))"#;
    let mut error = std::ptr::null_mut();
    // SAFETY: the profile is a static C string. sandbox_init owns the error allocation.
    unsafe {
        let result = sandbox_init(profile.as_ptr(), 0, &mut error);
        if !error.is_null() {
            sandbox_free_error(error);
        }
        result == 0
    }
}

/// What the app does when started with `FLAG`: reads one SVG from its input, writes the
/// declared size (two numbers of four bytes) and the PNG to its output, and returns the exit
/// code. It opens no window and reads nothing else.
pub fn child() -> i32 {
    use std::io::{Read, Write};
    #[cfg(target_os = "macos")]
    if !sandbox() {
        return 2;
    }
    // Enumerating system fonts temporarily maps large files. Measure the
    // rendering allowance once that setup is over, before reading stdin.
    let options = options();
    if !limit_memory() {
        return 2;
    }
    let mut bytes = Vec::new();
    if std::io::stdin().take(MAX_FILE as u64 + 1).read_to_end(&mut bytes).is_err() {
        return 2;
    }
    match render(&bytes, &options) {
        Ok(drawn) => {
            let mut out = std::io::stdout().lock();
            let head = [drawn.declared.0.to_le_bytes(), drawn.declared.1.to_le_bytes()].concat();
            if out.write_all(&head).and_then(|_| out.write_all(&drawn.png)).and_then(|_| out.flush()).is_ok() { 0 } else { 2 }
        }
        Err(Refused::TooLarge) => 3,
        Err(_) => 1,
    }
}

/// Renders an SVG in a process of its own: this program started with `FLAG`, given the bytes as
/// its input, with nothing of this process's environment, and stopped when it takes longer than
/// `TIME`. `scratch` is a folder of the app's own, for the file the bytes are handed over in.
pub fn render_apart(scratch: &Path, bytes: &[u8]) -> Result<Rendered, Refused> {
    use std::io::{Seek, Write};
    if bytes.len() > MAX_FILE {
        return Err(Refused::TooLarge);
    }
    let program = std::env::current_exe().map_err(|_| Refused::Unreadable)?;
    // The bytes go in as a file with no name: nothing waits on a pipe, and nothing is left behind.
    let hand_over = || -> std::io::Result<std::fs::File> {
        static NEXT: std::sync::atomic::AtomicUsize = std::sync::atomic::AtomicUsize::new(0);
        std::fs::create_dir_all(scratch)?;
        let at = scratch.join(format!(".svg-{}-{}", std::process::id(), NEXT.fetch_add(1, std::sync::atomic::Ordering::Relaxed)));
        let _ = std::fs::remove_file(&at);
        let mut file = std::fs::OpenOptions::new().read(true).write(true).create_new(true).open(&at)?;
        let _ = std::fs::remove_file(&at);
        file.write_all(bytes)?;
        file.rewind()?;
        Ok(file)
    };
    let input = hand_over().map_err(|_| Refused::Unreadable)?;
    let mut cmd = std::process::Command::new(program);
    cmd.arg(FLAG).env_clear().current_dir("/").stdin(input);
    // Darwin's medium malloc zone can reserve more than the entire allowance
    // for a single small allocation. Keep the allocator's reservations small.
    #[cfg(target_os = "macos")]
    cmd.env("MallocSpaceEfficient", "1");
    let out = crate::git::capped_output(cmd, TIME, 8 + MAX_PNG).map_err(|_| Refused::Unreadable)?;
    match out.status.code() {
        Some(0) if out.stdout.len() > 8 => {
            let number = |at: usize| u32::from_le_bytes([out.stdout[at], out.stdout[at + 1], out.stdout[at + 2], out.stdout[at + 3]]);
            Ok(Rendered { declared: (number(0), number(4)), png: out.stdout[8..].to_vec() })
        }
        Some(3) => Err(Refused::TooLarge),
        _ => Err(Refused::Unreadable),
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn render(bytes: &[u8]) -> Result<Rendered, Refused> {
        super::render(bytes, &options())
    }

    #[cfg(target_os = "macos")]
    #[test]
    fn renderer_limits_are_enforced() {
        // Never sandbox the test runner that owns the rest of the suite.
        const PROBE: &str = "COOP_TEST_SVG_LIMITS";
        if std::env::var_os(PROBE).is_none() {
            let mut probe = std::process::Command::new(std::env::current_exe().unwrap());
            probe.args(["--exact", "svg_picture::tests::renderer_limits_are_enforced"]).env(PROBE, "1");
            assert_eq!(probe.status().unwrap().code(), Some(42));
            return;
        }
        assert!(std::fs::File::open("/etc/hosts").is_ok());
        assert!(sandbox());
        assert!(limit_memory());
        assert_eq!(std::fs::File::open("/etc/hosts").unwrap_err().kind(), std::io::ErrorKind::PermissionDenied);
        assert_eq!(std::net::TcpListener::bind("127.0.0.1:0").unwrap_err().kind(), std::io::ErrorKind::PermissionDenied);
        // SAFETY: an anonymous mapping with no fixed address, in this disposable process.
        let map = unsafe {
            libc::mmap(
                std::ptr::null_mut(),
                2 * MEMORY as usize,
                libc::PROT_READ | libc::PROT_WRITE,
                libc::MAP_ANON | libc::MAP_PRIVATE,
                -1,
                0,
            )
        };
        assert_eq!(map, libc::MAP_FAILED);
        assert_eq!(std::io::Error::last_os_error().raw_os_error(), Some(libc::ENOMEM));
        std::process::exit(42);
    }

    #[test]
    fn the_largest_incompressible_canvas_fits_the_pipe() {
        let mut n = 1u32;
        let canvas = image::RgbaImage::from_fn(1024, 1024, |_, _| {
            n ^= n << 13;
            n ^= n >> 17;
            n ^= n << 5;
            image::Rgba(n.to_le_bytes())
        });
        let mut png = std::io::Cursor::new(Vec::new());
        canvas.write_to(&mut png, image::ImageFormat::Png).unwrap();
        assert!(png.position() <= MAX_PNG);
    }

    fn size(png: &[u8]) -> (u32, u32) {
        let (_, w, h) = crate::picture::measure(png.len() as u64, std::io::Cursor::new(png), u64::MAX).unwrap();
        (w, h)
    }

    fn pixel(png: &[u8], x: u32, y: u32) -> [u8; 4] {
        image::load_from_memory(png).unwrap().to_rgba8().get_pixel(x, y).0
    }

    // An icon is enlarged, a poster is reduced, and both keep their shape and declared size.
    #[test]
    fn an_svg_is_rendered_to_a_bounded_picture() {
        let icon = render(
            br##"<svg xmlns="http://www.w3.org/2000/svg" width="24" height="12"><rect width="24" height="12" fill="#ff0000"/></svg>"##,
        )
        .unwrap();
        assert_eq!((icon.declared, size(&icon.png)), ((24, 12), (256, 128)));
        assert_eq!(pixel(&icon.png, 100, 60), [255, 0, 0, 255]);
        let poster = render(br#"<svg xmlns="http://www.w3.org/2000/svg" width="100000" height="50000"><rect width="100%" height="100%" fill="blue"/></svg>"#).unwrap();
        assert_eq!((poster.declared, size(&poster.png)), ((100_000, 50_000), (1024, 512)));
        let thin = render(br#"<svg xmlns="http://www.w3.org/2000/svg" width="9000000" height="1"/>"#).unwrap();
        assert_eq!(size(&thin.png), (1024, 1));
        // Half transparent stays half transparent, with its own color.
        let glass = render(br##"<svg xmlns="http://www.w3.org/2000/svg" width="300" height="300"><rect width="300" height="300" fill="#00ff00" fill-opacity="0.5"/></svg>"##).unwrap();
        let [r, g, b, a] = pixel(&glass.png, 10, 10);
        assert!(r == 0 && g >= 254 && b == 0 && (127..=128).contains(&a));
    }

    // Nothing outside the SVG's own text is read: a picture named by path is left out, though the
    // file is there and is a picture; the same picture embedded as data is drawn.
    #[test]
    fn an_svg_loads_no_file_it_names() {
        let dir = std::env::temp_dir().join(format!("coop-gui-svg-{}", std::process::id()));
        std::fs::create_dir_all(&dir).unwrap();
        let secret = dir.join("secret.png");
        let mut png = std::io::Cursor::new(Vec::new());
        image::RgbaImage::from_pixel(8, 8, image::Rgba([255, 0, 0, 255])).write_to(&mut png, image::ImageFormat::Png).unwrap();
        std::fs::write(&secret, png.get_ref()).unwrap();
        let page = |href: &str| {
            format!(
                r#"<svg xmlns="http://www.w3.org/2000/svg" xmlns:xlink="http://www.w3.org/1999/xlink" width="256" height="256"><image width="256" height="256" xlink:href="{href}"/></svg>"#
            )
        };
        for href in [secret.to_str().unwrap().to_string(), format!("file://{}", secret.display())] {
            assert_eq!(pixel(&render(page(&href).as_bytes()).unwrap().png, 128, 128), [0, 0, 0, 0], "{href}");
        }
        use std::fmt::Write;
        let coded = {
            const TABLE: &[u8] = b"ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/";
            let mut text = String::new();
            for chunk in png.get_ref().chunks(3) {
                let n = chunk.iter().enumerate().fold(0u32, |n, (i, b)| n | u32::from(*b) << (16 - 8 * i));
                for k in 0..4 {
                    let _ = text.write_char(if k <= chunk.len() { TABLE[(n >> (18 - 6 * k)) as usize & 63] as char } else { '=' });
                }
            }
            text
        };
        assert_eq!(pixel(&render(page(&format!("data:image/png;base64,{coded}")).as_bytes()).unwrap().png, 128, 128), [255, 0, 0, 255]);
        // An SVG inside the SVG is not drawn either.
        assert_eq!(pixel(&render(page("data:image/svg+xml;utf8,&lt;svg xmlns='http://www.w3.org/2000/svg'&gt;&lt;rect width='9' height='9'/&gt;&lt;/svg&gt;").as_bytes()).unwrap().png, 128, 128), [0, 0, 0, 0]);
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn an_svg_the_app_does_not_render_is_refused() {
        assert!(matches!(render(&vec![b' '; MAX_FILE + 1]), Err(Refused::TooLarge)));
        // Compressed: a megabyte of it could unpack to gigabytes.
        assert!(matches!(render(&[0x1f, 0x8b, 8, 0, 0, 0, 0, 0]), Err(Refused::Unreadable)));
        assert!(matches!(render(b"not an svg"), Err(Refused::Unreadable)));
        assert!(matches!(render(br#"<svg xmlns="http://www.w3.org/2000/svg" width="0" height="0"/>"#), Err(Refused::Unreadable)));
        // Entities that multiply are stopped by the parser, not expanded.
        let bomb = r#"<?xml version="1.0"?><!DOCTYPE svg [<!ENTITY a "aaaaaaaaaa"><!ENTITY b "&a;&a;&a;&a;&a;&a;&a;&a;&a;&a;"><!ENTITY c "&b;&b;&b;&b;&b;&b;&b;&b;&b;&b;"><!ENTITY d "&c;&c;&c;&c;&c;&c;&c;&c;&c;&c;"><!ENTITY e "&d;&d;&d;&d;&d;&d;&d;&d;&d;&d;"><!ENTITY f "&e;&e;&e;&e;&e;&e;&e;&e;&e;&e;"><!ENTITY g "&f;&f;&f;&f;&f;&f;&f;&f;&f;&f;">]><svg xmlns="http://www.w3.org/2000/svg" width="10" height="10"><text>&g;</text></svg>"#;
        let begun = std::time::Instant::now();
        let _ = render(bomb.as_bytes());
        assert!(begun.elapsed() < Duration::from_secs(20));
    }
}
