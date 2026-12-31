// SPDX-License-Identifier: GPL-3.0-or-later

//! lambe-tui-dev: a trial ratatui front end for the lambe dashboard.

mod app;
mod bridge;
mod data;
mod filter;
#[cfg(test)]
mod tests;
mod theme;
mod view;

use std::io::{IsTerminal, Read};
use std::process::{Command, ExitCode, Stdio};
use std::time::{Duration, Instant};

use tui_kit::Flow;
use tui_kit::crossterm::event::{
    self, DisableMouseCapture, EnableMouseCapture, Event, KeyEvent, KeyEventKind,
};
use tui_kit::crossterm::execute;
use tui_kit::ratatui::{self, Frame};

use crate::app::App;

impl tui_kit::App for App {
    fn draw(&mut self, frame: &mut Frame) {
        view::draw(self, frame);
    }

    fn key(&mut self, key: KeyEvent) -> Flow {
        self.on_key(key)
    }

    fn tick(&mut self) -> Flow {
        self.on_tick()
    }
}

const USAGE: &str = "usage:
  lambe-tui-dev [--config FILE] [--store NAME] [--engine PATH]
  lambe-tui-dev --snapshot FILE|-

The engine is a lambe build with `tui --bridge`: --engine, LAMBE_ENGINE,
lambe-engine-dev beside this binary, then lambe on PATH.";

struct Options {
    engine: Option<String>,
    snapshot: Option<String>,
    pass: Vec<String>,
}

fn options(args: impl Iterator<Item = String>) -> Result<Option<Options>, String> {
    let mut out = Options {
        engine: None,
        snapshot: None,
        pass: Vec::new(),
    };
    let mut args = args;
    while let Some(arg) = args.next() {
        let (flag, value) = match arg.split_once('=') {
            Some((f, v)) => (f.to_string(), Some(v.to_string())),
            None => (arg, None),
        };
        let name = flag.trim_start_matches('-');
        if matches!(name, "help" | "h") {
            return Ok(None);
        }
        if !matches!(name, "config" | "store" | "engine" | "snapshot") {
            return Err(format!("unknown argument {flag}\n{USAGE}"));
        }
        let value = value
            .or_else(|| args.next())
            .filter(|v| !v.is_empty())
            .ok_or_else(|| format!("{flag} needs a value"))?;
        match name {
            "engine" => out.engine = Some(value),
            "snapshot" => out.snapshot = Some(value),
            _ => out.pass.extend([format!("--{name}"), value]),
        }
    }
    if out.snapshot.is_some() && !out.pass.is_empty() {
        return Err("--snapshot cannot be combined with --config or --store".into());
    }
    Ok(Some(out))
}

fn default_engine() -> String {
    std::env::var("LAMBE_ENGINE").unwrap_or_else(|_| {
        std::env::current_exe()
            .ok()
            .map(|p| p.with_file_name("lambe-engine-dev"))
            .filter(|p| p.is_file())
            .map_or_else(|| "lambe".into(), |p| p.display().to_string())
    })
}

const TICK: Duration = Duration::from_millis(100);

fn mouse(on: bool) {
    let mut out = std::io::stdout();
    let _ = if on {
        execute!(out, EnableMouseCapture)
    } else {
        execute!(out, DisableMouseCapture)
    };
}

/// Owns the terminal until the app wants out. The kit's loop has no mouse, so
/// this one is ours.
fn session(app: &mut App) -> std::io::Result<()> {
    let mut terminal = ratatui::try_init()?;
    mouse(true);
    let mut ticked = Instant::now();
    let result = (|| loop {
        if ticked.elapsed() >= TICK {
            ticked = Instant::now();
            if app.on_tick() == Flow::Exit {
                return Ok(());
            }
        }
        terminal.draw(|frame| view::draw(app, frame))?;
        if !event::poll(TICK.saturating_sub(ticked.elapsed()))? {
            continue;
        }
        // Take everything queued before drawing, so a wheel spin stays smooth.
        loop {
            match event::read()? {
                Event::Key(key) if key.kind != KeyEventKind::Release => {
                    if app.on_key(key) == Flow::Exit {
                        return Ok(());
                    }
                }
                Event::Mouse(event) => app.on_mouse(event),
                _ => {}
            }
            if !event::poll(Duration::ZERO)? {
                break;
            }
        }
    })();
    mouse(false);
    ratatui::restore();
    result
}

fn start(options: Options) -> Result<(), String> {
    if !std::io::stdout().is_terminal() {
        return Err("needs an interactive terminal; use `lambe logs --follow` for pipes".into());
    }
    let mut app = match &options.snapshot {
        Some(source) => {
            let mut data = Vec::new();
            let limit = (4 << 20) + 1;
            let read = if source == "-" {
                std::io::stdin().lock().take(limit).read_to_end(&mut data)
            } else {
                std::fs::File::open(source).and_then(|f| f.take(limit).read_to_end(&mut data))
            };
            read.map_err(|e| format!("read snapshot: {e}"))?;
            let (snapshot, alive) = data::parse_saved(&data)?;
            App::saved(snapshot, alive)
        }
        None => {
            let engine = options.engine.unwrap_or_else(default_engine);
            let mut app = App::new(Some(bridge::Bridge::start(&engine, &options.pass)?));
            if let Ok(name) = std::fs::read_to_string("/proc/sys/kernel/hostname") {
                app.host = name
                    .trim()
                    .split('.')
                    .next()
                    .unwrap_or("localhost")
                    .to_string();
            }
            app
        }
    };
    app.theme = theme::Theme::detect();
    let hook = std::panic::take_hook();
    std::panic::set_hook(Box::new(move |info| {
        mouse(false);
        hook(info);
    }));
    use signal_hook::consts::{SIGHUP, SIGINT, SIGTERM};
    for signal in [SIGHUP, SIGINT, SIGTERM] {
        signal_hook::flag::register(signal, app.quit.clone()).map_err(|e| e.to_string())?;
    }
    loop {
        app.poll();
        session(&mut app).map_err(|e| e.to_string())?;
        // The terminal is ours again; run the editor or shell, then return.
        let Some(external) = app.external.take() else {
            return Ok(());
        };
        let tty = std::fs::File::open("/dev/tty").map_or_else(|_| Stdio::inherit(), Stdio::from);
        if let Err(e) = Command::new(&external.program)
            .args(&external.args)
            .current_dir(&external.dir)
            .stdin(tty)
            .status()
        {
            app.show_toast(format!("{}: {e}", external.program), true);
        }
    }
}

fn main() -> ExitCode {
    let result = match options(std::env::args().skip(1)) {
        Ok(Some(o)) => start(o),
        Ok(None) => {
            println!("{USAGE}");
            Ok(())
        }
        Err(e) => Err(e),
    };
    match result {
        Ok(()) => ExitCode::SUCCESS,
        Err(e) => {
            eprintln!("lambe-tui-dev: {e}");
            ExitCode::FAILURE
        }
    }
}
