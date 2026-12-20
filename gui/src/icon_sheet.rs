//! The icon sheet: every glyph at the four icon sizes on a 1x and a 2x screen, beside its
//! neighbors, every state beside its plain form, and every motion beside its still form, so a
//! picture is judged at the size a person sees it. Screenshot builds only:
//! `COOP_GUI_ICONS=2x coop-gui --shot <file>`, or `1x`.

use std::time::Duration;

use gpui::prelude::*;
use gpui::{App, Bounds, Context, Div, Window, WindowBounds, WindowOptions, div, px, size};

use crate::glyph::{Drawn, Glyph, State};
use crate::pieces::icon;
use crate::theme;

const SIZES: [f32; 4] = [theme::ICON_XS, theme::ICON_SM, theme::ICON_MD, theme::ICON_LG];
const COLUMNS: usize = 5;
const ROW: f32 = 22.;

/// The sheet at one screen density. On the 2x canvas the whole 1x sheet is laid out at half size,
/// so each device pixel is one pixel of a 1x screen; the shot keeps only its quarter.
struct IconSheet {
    k: f32,
    /// The window's size in points at 2x.
    size: (f32, f32),
}

impl IconSheet {
    fn px(&self, v: f32) -> gpui::Pixels {
        px(v * self.k)
    }

    fn label(&self, text: impl Into<gpui::SharedString>) -> Div {
        div().text_size(self.px(theme::TEXT_SM)).text_color(theme::muted()).child(text.into()) // scale: the sheet draws its labels at 1x or 2x
    }

    fn cell(&self, glyph: Drawn, size: f32) -> Div {
        div().w(self.px(theme::ICON_LG)).h(self.px(ROW)).flex().items_center().child(icon(glyph, size * self.k, theme::body()))
    }

    fn row(&self, glyph: Drawn) -> Div {
        let name = match glyph.state {
            State::Rest => format!("{:?}", glyph.glyph),
            state => format!("{:?} · {state:?}", glyph.glyph),
        };
        div()
            .h(self.px(ROW))
            .flex()
            .items_center()
            .gap(self.px(theme::SPACE_8))
            .child(self.label(name).w(self.px(150.)).whitespace_nowrap())
            .children(SIZES.map(|s| self.cell(glyph, s)))
    }

    /// A meaning that moves: its resting picture, a frame of its motion and its still form, each
    /// at 11 and 15 points.
    fn motion_row(&self, glyph: Glyph) -> Div {
        let pair = |hold: Option<bool>| {
            div().flex().gap(self.px(theme::SPACE_8)).children([theme::ICON_XS, theme::ICON_MD].map(|size| {
                let mark = match hold {
                    None => div().child(icon(glyph, size * self.k, theme::body())),
                    Some(held) => crate::charts::moving(glyph, size * self.k, theme::body(), Some(held)),
                };
                div().w(self.px(theme::ICON_LG)).h(self.px(ROW)).flex().items_center().child(mark)
            }))
        };
        div()
            .h(self.px(ROW))
            .flex()
            .items_center()
            .gap(self.px(theme::SPACE_16))
            .child(self.label(format!("{glyph:?}")).w(self.px(110.)))
            .child(pair(None))
            .child(pair(Some(false)))
            .child(pair(Some(true)))
    }

    /// Every glyph in one line at one size, as a toolbar shows them: a picture heavier or lighter
    /// than its neighbors stands out here.
    fn strip(&self, size: f32) -> Div {
        div().flex().flex_wrap().gap(self.px(theme::SPACE_8)).children(Glyph::ALL.iter().map(|g| icon(*g, size * self.k, theme::body())))
    }
}

impl Render for IconSheet {
    fn render(&mut self, _: &mut Window, _: &mut Context<Self>) -> impl IntoElement {
        // Each meaning, then each of its states beside it in the same column.
        let all: Vec<Drawn> = Glyph::ALL.iter().flat_map(|g| std::iter::once(Drawn::from(*g)).chain(g.states().iter().map(|s| g.at(*s)))).collect();
        let per = all.len().div_ceil(COLUMNS);
        let moving: Vec<Glyph> = Glyph::ALL.iter().copied().filter(|g| g.motion().is_some()).collect();
        let density = if self.k < 1. { "1x" } else { "2x" };
        div()
            .w(self.px(self.size.0))
            .h(self.px(self.size.1))
            .bg(theme::bg())
            .font_family(theme::SANS)
            .p(self.px(theme::SPACE_24))
            .flex()
            .flex_col()
            .gap(self.px(theme::SPACE_16))
            .child(self.label(format!("Icons on a {density} screen. Each row: 11, 13, 15 and 17 points; a state follows its plain form.")))
            .child(div().flex().gap(self.px(theme::SPACE_32)).children(all.chunks(per).map(|part| {
                div().flex().flex_col().children(part.iter().map(|g| self.row(*g)))
            })))
            .child(self.label("Motions: at rest, moving (one frame), held still; each at 11 and 15 points"))
            .child(div().flex().gap(self.px(theme::SPACE_32)).children(moving.chunks(moving.len().div_ceil(4)).map(|part| {
                div().flex().flex_col().children(part.iter().map(|g| self.motion_row(*g)))
            })))
            .child(self.label("Neighbors at 13 and at 11 points"))
            .child(self.strip(theme::ICON_SM))
            .child(self.strip(theme::ICON_XS))
    }
}

/// Renders the sheet to a PNG and quits. `COOP_GUI_ICONS=1x` draws it as a 1x screen shows it.
pub fn shoot(cx: &mut App, path: String, (w, h): (f32, f32)) {
    let one_x = std::env::var("COOP_GUI_ICONS").is_ok_and(|v| v == "1x");
    let options = WindowOptions {
        window_bounds: Some(WindowBounds::Windowed(Bounds::centered(None, size(px(w), px(h)), cx))),
        show: false,
        focus: false,
        ..Default::default()
    };
    let window = cx.open_window(options, move |_, cx| cx.new(|_| IconSheet { k: if one_x { 0.5 } else { 1. }, size: (w, h) }));
    cx.spawn(async move |cx| {
        let Ok(window) = window.await else {
            eprintln!("coop-gui: could not open the icon sheet");
            return cx.update(|cx| cx.quit());
        };
        let any: gpui::AnyWindowHandle = window.into();
        // The first frames start the pictures' loads; the captured one draws them.
        for _ in 0..3 {
            let _ = cx.update_window(any, |_, window, cx| window.draw(cx).clear(cx));
            cx.background_executor().timer(Duration::from_millis(200)).await;
        }
        let result = cx.update_window(any, |_, window, cx| {
            window.draw(cx).clear(cx);
            window.render_to_image()
        });
        let result = result.map(|r| r.map(|image| if one_x { image::imageops::crop_imm(&image, 0, 0, w as u32, h as u32).to_image() } else { image }));
        match result {
            Ok(Ok(image)) => match image.save(&path) {
                Ok(()) => println!("{path} {}x{}", image.width(), image.height()),
                Err(err) => eprintln!("coop-gui: could not write {path}: {err}"),
            },
            Ok(Err(err)) => eprintln!("coop-gui: could not render the icon sheet: {err:#}"),
            Err(err) => eprintln!("coop-gui: the icon sheet closed before the shot: {err:#}"),
        }
        cx.update(|cx| cx.quit());
    })
    .detach();
}
