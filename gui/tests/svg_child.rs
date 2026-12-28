// Exercise the same executable and stdio protocol as the window.
use std::io::{Seek, Write};
use std::process::{Command, Output, Stdio};

fn draw(svg: &str) -> Output {
    let path = std::env::temp_dir().join(format!("coop-svg-input-{}", std::process::id()));
    let mut file = std::fs::OpenOptions::new().read(true).write(true).create_new(true).open(&path).unwrap();
    std::fs::remove_file(path).unwrap();
    file.write_all(svg.as_bytes()).unwrap();
    file.rewind().unwrap();
    Command::new(env!("CARGO_BIN_EXE_coop-gui"))
        .arg("--render-svg")
        .env_clear()
        .env("MallocSpaceEfficient", "1")
        .current_dir("/")
        .stdin(Stdio::from(file))
        .output()
        .unwrap()
}

#[test]
fn preview_child_keeps_text_but_stops_excessive_layers() {
    let page = |body: &str| format!(r#"<svg xmlns="http://www.w3.org/2000/svg" width="1024" height="1024">{body}</svg>"#);
    let text = draw(&page(r#"<text x="50" y="80" font-family="Helvetica" font-size="40">Hello</text>"#));
    assert!(text.status.success(), "{}", String::from_utf8_lossy(&text.stderr));
    assert_eq!(&text.stdout[..8], [0, 4, 0, 0, 0, 4, 0, 0]);
    let pixels = image::load_from_memory(&text.stdout[8..]).unwrap().into_rgba8();
    assert!(pixels.pixels().any(|p| p[3] != 0));

    // Each isolated opacity group holds a full RGBA surface until the inner one returns.
    let layers = format!(r#"{}<rect width="1024" height="1024"/>{}"#, r#"<g opacity="0.9">"#.repeat(90), "</g>".repeat(90));
    let refused = draw(&page(&layers));
    assert!(!refused.status.success());
    assert!(refused.stdout.is_empty());
}
