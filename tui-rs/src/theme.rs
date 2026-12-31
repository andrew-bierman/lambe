// SPDX-License-Identifier: GPL-3.0-or-later

//! Colours come from the terminal's own theme: the sixteen ANSI colours and its
//! default background. When the terminal reports its foreground and background,
//! the quiet shades are mixed from those two, so light and dark both work.

use tui_kit::ratatui::style::{Color, Modifier, Style};

pub const TEXT: Color = Color::Reset;
pub const ACCENT: Color = Color::Magenta;
pub const GOOD: Color = Color::Green;
pub const WARN: Color = Color::Yellow;
pub const BAD: Color = Color::Red;
pub const LIVE: Color = Color::Blue;

type Rgb = (u8, u8, u8);

#[derive(Clone, Copy, Debug)]
pub struct Theme {
    /// Secondary text.
    pub muted: Style,
    /// Borders, rules and gauge tracks.
    pub faint: Style,
    /// The selected row.
    pub selected: Style,
    /// NO_COLOR: attributes only.
    pub plain: bool,
}

impl Default for Theme {
    fn default() -> Self {
        Theme {
            muted: Style::new().add_modifier(Modifier::DIM),
            faint: Style::new().add_modifier(Modifier::DIM),
            selected: Style::new().add_modifier(Modifier::REVERSED),
            plain: false,
        }
    }
}

impl Theme {
    pub fn from_colors(fg: Rgb, bg: Rgb) -> Self {
        let mix = |part: u16| {
            let channel =
                |f: u8, b: u8| ((u16::from(f) * part + u16::from(b) * (100 - part)) / 100) as u8;
            Color::Rgb(
                channel(fg.0, bg.0),
                channel(fg.1, bg.1),
                channel(fg.2, bg.2),
            )
        };
        Theme {
            muted: Style::new().fg(mix(62)),
            faint: Style::new().fg(mix(30)),
            selected: Style::new().bg(mix(14)).add_modifier(Modifier::BOLD),
            plain: false,
        }
    }

    /// `LAMBE_THEME=dark|light|ansi` overrides what the terminal reports.
    /// Call before raw mode: it asks the terminal for its colours.
    pub fn detect() -> Self {
        let set = |n: &str| std::env::var(n).unwrap_or_default().trim().to_lowercase();
        let mut theme = match set("LAMBE_THEME").as_str() {
            "dark" => Theme::from_colors((0xd8, 0xd8, 0xd8), (0x12, 0x12, 0x16)),
            "light" => Theme::from_colors((0x20, 0x20, 0x24), (0xfa, 0xfa, 0xf8)),
            "ansi" => Theme::default(),
            _ => terminal_colorsaurus::color_palette(Default::default())
                .map(|p| {
                    Theme::from_colors(p.foreground.scale_to_8bit(), p.background.scale_to_8bit())
                })
                .unwrap_or_default(),
        };
        theme.plain = !set("NO_COLOR").is_empty();
        theme
    }
}
