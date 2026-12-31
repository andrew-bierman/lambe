// SPDX-License-Identifier: GPL-3.0-or-later

//! Draws the factory floor: a status bar, the queue grouped by what each run
//! needs, the selected run's live output, and popups for everything modal.

use std::time::Duration;

use chrono::Local;
use tui_kit::ratatui::Frame;
use tui_kit::ratatui::layout::{Alignment, Constraint, Layout, Rect};
use tui_kit::ratatui::style::{Color, Modifier, Style};
use tui_kit::ratatui::text::{Line, Span};
use tui_kit::ratatui::widgets::{
    Block, BorderType, Cell, Clear, LineGauge, Padding, Paragraph, Row, Scrollbar,
    ScrollbarOrientation, ScrollbarState, Sparkline, Table, TableState,
};
use tui_kit::{fit, fit_end, spin, wrap};
use unicode_width::{UnicodeWidthChar, UnicodeWidthStr};

use crate::app::{App, Form, Input, Mode, View};
use crate::data::{self, *};
use crate::filter;
use crate::theme::{ACCENT, BAD, GOOD, LIVE, TEXT, Theme, WARN};

const STALE_AFTER: Duration = Duration::from_secs(90);
const WEDGED_AFTER: Duration = Duration::from_secs(150);
/// From this width the list and the run sit side by side.
const SPLIT_AT: u16 = 120;

fn span(text: impl AsRef<str>, style: impl Into<Style>) -> Span<'static> {
    Span::styled(tui_kit::clean(text.as_ref()), style.into())
}

fn ink(color: Color) -> Style {
    Style::new().fg(color)
}

fn strong(color: Color) -> Style {
    ink(color).add_modifier(Modifier::BOLD)
}

fn chip(text: impl AsRef<str>, color: Color) -> Span<'static> {
    span(
        format!(" {} ", text.as_ref()),
        strong(color).add_modifier(Modifier::REVERSED),
    )
}

fn phase_ink(phase: &str) -> (&'static str, Color) {
    match phase {
        "running" => ("▶", LIVE),
        "ready" => ("◇", GOOD),
        "blocked" => ("!", WARN),
        "gating" | "preparing" | "claiming" => ("◉", LIVE),
        "stopped: gate green" => ("✓", GOOD),
        CLOSED_EXTERNALLY => ("◌", TEXT),
        p if p.starts_with("stopped:") => ("✗", BAD),
        "retry" | "deferred" | "interrupted" => ("↻", WARN),
        _ => ("○", TEXT),
    }
}

/// Glyph, colour and word of a run. An active phase of a stopped daemon reads
/// `(running)`: saying it is running would be a lie.
fn present(app: &App, run: &Run, now: Time) -> (&'static str, Color, String) {
    let stalled = app.alive && !silent_for(run, now, app.stall_after).is_zero();
    let (mut glyph, mut color) = phase_ink(&run.phase);
    let mut word = phase_word(&run.phase, stalled);
    if stalled {
        (glyph, color) = ("⚠", BAD);
    } else if !app.alive && is_active(&run.phase) {
        (glyph, color, word) = ("◌", TEXT, format!("({word})"));
    } else if run.phase == "running" {
        glyph = spin(app.frame);
    }
    (glyph, color, word)
}

/// Time to retry, silence, time since output or since the last update.
fn row_age(app: &App, run: &Run, now: Time) -> String {
    let history = app.view == View::History;
    let silent = if app.alive {
        silent_for(run, now, app.stall_after)
    } else {
        Duration::ZERO
    };
    if !silent.is_zero() {
        return age(silent);
    }
    let ago = |t: Time| {
        if is_set(t) {
            age(elapsed(now, t))
        } else {
            String::new()
        }
    };
    if history && is_set(run.updated_at) {
        ago(run.updated_at)
    } else if is_set(run.wake_at) && app.alive {
        countdown(now, run.wake_at)
    } else if matches!(run.phase.as_str(), "ready" | "blocked") {
        String::new()
    } else if !app.alive || run.phase.starts_with("stopped") {
        ago(run.updated_at)
    } else {
        ago(run.last_output_at)
    }
}

/// `text` as spans, underlining what the filter matched.
fn marked(terms: &[filter::Term], field: usize, text: &str, style: Style) -> Line<'static> {
    Line::from(
        filter::mark(terms, field, text)
            .into_iter()
            .map(|(piece, hit)| {
                if hit {
                    span(piece, strong(ACCENT).add_modifier(Modifier::UNDERLINED))
                } else {
                    span(piece, style)
                }
            })
            .collect::<Vec<_>>(),
    )
}

// ---- health ----

struct Health {
    glyph: &'static str,
    word: &'static str,
    color: Color,
    age: Option<Duration>,
    ok: bool,
}

fn health(app: &App, now: Time) -> Health {
    let since = |t: Time| is_set(t).then(|| elapsed(now, t));
    let make = |glyph, word, color, age, ok| Health {
        glyph,
        word,
        color,
        age,
        ok,
    };
    let updated = since(app.snapshot.updated_at);
    if app.saved {
        make("◌", "snapshot", TEXT, None, true)
    } else if app.error.is_some() {
        make("✖", "unreadable", BAD, updated, false)
    } else if app.missing {
        make("○", "no data", TEXT, updated, false)
    } else if !is_set(app.snapshot.updated_at) {
        make("○", "waiting", TEXT, None, true)
    } else if !app.alive {
        make("■", "stopped", BAD, updated, false)
    } else {
        match since(app.snapshot.tick_at) {
            Some(a) if a >= WEDGED_AFTER => make("▲", "wedged", BAD, Some(a), false),
            Some(a) if a >= STALE_AFTER => make("▲", "stale", WARN, Some(a), false),
            _ => make("●", "running", GOOD, None, true),
        }
    }
}

fn store_trouble(app: &App) -> String {
    ["down", "failing"]
        .iter()
        .filter_map(|state| {
            let n = app
                .snapshot
                .stores
                .iter()
                .filter(|s| s.state == *state)
                .count();
            (n > 0).then(|| format!("{n} {state}"))
        })
        .collect::<Vec<_>>()
        .join(", ")
}

/// The one-line explanation of an unhealthy state.
fn banner(app: &App, now: Time) -> Option<(String, Color)> {
    if app.saved {
        return None;
    }
    let h = health(app, now);
    let lead = format!("{} {}", h.glyph, h.word);
    let a = h.age.map(age).unwrap_or_default();
    let text = match h.word {
        "stopped" => {
            format!("{lead} · last update {a} ago · rows show its last state · start `lambe run`")
        }
        "stale" => {
            format!("{lead} · loop quiet for {a} · rows may be out of date · check the daemon log")
        }
        "wedged" => {
            format!("{lead} · loop not ticking for {a} · rows are frozen · restart the daemon")
        }
        "no data" if h.age.is_some() => format!(
            "{lead} · snapshot file removed, last update {a} ago · showing last data · start `lambe run`"
        ),
        "no data" => format!("{lead} · no live snapshot yet · start `lambe run`"),
        "unreadable" => {
            let why = fit(&one_line(app.error.as_deref().unwrap_or_default()), 48);
            format!("{lead} · {why} · showing data from {a} ago · r retries")
        }
        _ => {
            let trouble = store_trouble(app);
            if trouble.is_empty() {
                return (app.readiness_error && app.view != View::History)
                    .then(|| ("▲ Queue unavailable · r retries".to_string(), WARN));
            }
            let broken: Vec<_> = app
                .snapshot
                .stores
                .iter()
                .filter(|s| s.state == "down" || s.state == "failing")
                .collect();
            let mut parts = vec![format!("▲ stores: {trouble}")];
            parts.extend(
                broken
                    .iter()
                    .take(3)
                    .map(|s| format!("{}: {}", one_line(&s.name), fit(&one_line(&s.error), 48))),
            );
            if broken.len() > 3 {
                parts.push(format!("{} more", broken.len() - 3));
            }
            return Some((parts.join(" · "), WARN));
        }
    };
    let color = if h.word == "stale" { WARN } else { h.color };
    Some((text, color))
}

fn workflows(app: &App) -> String {
    let mut names: Vec<String> = Vec::new();
    for run in app.snapshot.runs.iter().chain(&app.snapshot.history) {
        let w = one_line(&run.workflow);
        if !w.is_empty() && !names.contains(&w) {
            names.push(w);
        }
    }
    match names.len() {
        0 => String::new(),
        1 => names.remove(0),
        n => format!("{n} workflows"),
    }
}

// ---- outcomes ----

#[derive(Default)]
struct Tally {
    working: usize,
    waiting: usize,
    stalled: usize,
    passed: usize,
    failed: usize,
    other: usize,
}

fn tally(app: &App, now: Time) -> Tally {
    let mut t = Tally::default();
    let live = app.snapshot.runs.iter().map(|r| (r, !app.alive));
    for (run, historical) in live.chain(app.snapshot.history.iter().map(|r| (r, true))) {
        if !historical && !silent_for(run, now, app.stall_after).is_zero() {
            t.stalled += 1;
        }
        match run.phase.as_str() {
            "stopped: gate green" => t.passed += 1,
            "stopped: gate red" | "stopped: gate escalation" => t.failed += 1,
            "running" | "gating" | "preparing" | "claiming" if !historical => t.working += 1,
            "retry" | "queued" | "deferred" | "interrupted" if !historical => t.waiting += 1,
            _ => t.other += 1,
        }
    }
    t
}

/// Attempts that finished in each of the last `n` hours, oldest first.
fn per_hour(app: &App, now: Time, n: usize) -> Vec<u64> {
    let mut hours = vec![0u64; n];
    for run in app.snapshot.history.iter().chain(&app.snapshot.runs) {
        if run.phase.starts_with("stopped:") && is_set(run.updated_at) {
            let back = (elapsed(now, run.updated_at).as_secs() / 3600) as usize;
            if back < n {
                hours[n - 1 - back] += 1;
            }
        }
    }
    hours
}

fn panel(theme: &Theme, focused: bool) -> Block<'static> {
    Block::bordered()
        .border_type(BorderType::Rounded)
        .border_style(if focused { ink(ACCENT) } else { theme.faint })
        .padding(Padding::horizontal(1))
}

fn title(text: impl AsRef<str>) -> Line<'static> {
    span(format!(" {} ", text.as_ref()), strong(TEXT)).into()
}

fn outcomes(app: &App, frame: &mut Frame, area: Rect, now: Time) {
    let theme = app.theme;
    let t = tally(app, now);
    let mut block = panel(&theme, false).title(title("Outcomes"));
    let decided = t.passed + t.failed;
    if let Some(rate) = (t.passed * 100 + decided / 2).checked_div(decided) {
        block = block.title(
            Line::from(span(format!(" {rate}% pass "), theme.muted)).alignment(Alignment::Right),
        );
    }
    let inner = block.inner(area);
    frame.render_widget(block, area);
    if inner.height < 3 {
        return;
    }
    let chart_height = if inner.height >= 14 {
        5
    } else {
        inner.height - 3
    };
    let [counts, _, chart, axis, _, recent] = Layout::vertical([
        Constraint::Length(1),
        Constraint::Length(1),
        Constraint::Length(chart_height),
        Constraint::Length(1),
        Constraint::Length(1),
        Constraint::Min(0),
    ])
    .areas(inner);
    latest(app, frame, recent, now);
    frame.render_widget(
        Line::from(vec![
            span(format!("✓ {} passed   ", t.passed), ink(GOOD)),
            span(format!("✗ {} failed   ", t.failed), ink(BAD)),
            span(format!("{} other", t.other), theme.muted),
        ]),
        counts,
    );
    // One bar per hour, two cells wide, as many as fit up to two days.
    let hours = (chart.width as usize / 2).min(48);
    let bars: Vec<u64> = per_hour(app, now, hours)
        .into_iter()
        .flat_map(|n| [n, n])
        .collect();
    let used = Rect {
        width: (hours * 2) as u16,
        ..chart
    };
    frame.render_widget(Sparkline::default().data(&bars).style(ink(LIVE)), used);
    frame.render_widget(
        Line::from(span(
            format!("finished per hour · last {hours} h"),
            theme.muted,
        )),
        axis,
    );
}

/// The last finished attempts, newest first.
fn latest(app: &App, frame: &mut Frame, area: Rect, now: Time) {
    if area.height < 3 {
        return;
    }
    let mut done: Vec<&Run> = app
        .snapshot
        .history
        .iter()
        .filter(|r| r.phase.starts_with("stopped:") && is_set(r.updated_at))
        .collect();
    done.sort_by_key(|r| std::cmp::Reverse(r.updated_at));
    let width = area.width as usize;
    let mut lines = vec![Line::from(span("Recently finished", strong(TEXT)))];
    for run in done.into_iter().take(area.height as usize - 1) {
        let (glyph, color) = phase_ink(&run.phase);
        let head = format!("{glyph} {:<10}", phase_word(&run.phase, false));
        let ago = age(elapsed(now, run.updated_at));
        let name = fit(
            &format!("{}  {}", run.issue_id, one_line(&run.title)),
            width.saturating_sub(head.width() + ago.width() + 2),
        );
        let gap = width.saturating_sub(head.width() + name.width() + ago.width() + 1);
        lines.push(Line::from(vec![
            span(head, ink(color)),
            span(format!(" {name}{}", " ".repeat(gap)), TEXT),
            span(ago, app.theme.muted),
        ]));
    }
    frame.render_widget(Paragraph::new(lines), area);
}

// ---- header ----

fn header(app: &mut App, frame: &mut Frame, area: Rect, now: Time) {
    let theme = app.theme;
    let h = health(app, now);
    let t = tally(app, now);
    let [top, tabs] =
        Layout::vertical([Constraint::Length(1), Constraint::Length(1)]).areas::<2>(area);

    let mut label = format!("{} {}", h.glyph, h.word);
    if let Some(a) = h.age.filter(|_| !h.ok) {
        label = format!("{label} {}", age(a));
    }
    let mut left = vec![
        chip("lambe", ACCENT),
        span(format!(" {label}"), strong(h.color)),
    ];

    let mut sections = [0usize; 4];
    for run in app.runs_for(View::Queue) {
        sections[app.section(&run, now)] += 1;
    }
    let [needs, working, waiting, _] = sections;
    let mut right = vec![
        span(format!("{working} working"), strong(LIVE)),
        span("   ", TEXT),
        span(
            format!("{needs} need you"),
            if needs > 0 { strong(WARN) } else { theme.muted },
        ),
    ];
    if t.stalled > 0 {
        right.push(span(format!("   ⚠ {} stalled", t.stalled), strong(BAD)));
    }
    right.push(span(format!("   {waiting} waiting "), theme.muted));

    let right_width: usize = right.iter().map(|s| s.content.width()).sum();
    let left_width: usize = left.iter().map(|s| s.content.width()).sum();
    let mut context = if app.saved {
        String::new()
    } else {
        app.host.clone()
    };
    let wf = workflows(app);
    if !wf.is_empty() {
        context += &format!("{}{wf}", if context.is_empty() { "" } else { " · " });
    }
    if app.combined() {
        context += &format!(" · {} stores", app.snapshot.stores.len());
    }
    let room = (top.width as usize).saturating_sub(left_width + right_width + 4);
    // Whole facts only: the host alone when the rest does not fit.
    if context.width() > room {
        context = context.split(" · ").next().unwrap_or_default().to_string();
    }
    if context.width() <= room {
        left.push(span(format!("  {context}"), theme.muted));
    }
    frame.render_widget(Line::from(left), top);
    frame.render_widget(Line::from(right).alignment(Alignment::Right), top);

    let list = [
        (View::Queue, "Queue"),
        (View::Attention, "Attention"),
        (View::History, "History"),
    ];
    let mut spans = Vec::new();
    let mut x = tabs.x;
    app.hits.tabs.clear();
    for (i, (view, name)) in list.into_iter().enumerate() {
        let n = app.runs_for(view).len();
        let text = format!(" {} {name} {n} ", i + 1);
        let width = text.width() as u16;
        app.hits.tabs.push((view, Rect::new(x, tabs.y, width, 1)));
        x += width + 1;
        let style = if view == app.view {
            strong(ACCENT).add_modifier(Modifier::REVERSED)
        } else if view == View::Attention && n > 0 {
            ink(WARN)
        } else {
            theme.muted
        };
        spans.push(span(text, style));
        spans.push(span(" ", TEXT));
    }
    let used: usize = spans.iter().map(|s| s.content.width()).sum();
    frame.render_widget(Line::from(spans), tabs);
    if is_set(app.snapshot.updated_at) {
        let stamp = format!(
            "updated {} ",
            app.snapshot
                .updated_at
                .with_timezone(&Local)
                .format("%H:%M:%S")
        );
        if used + stamp.width() < tabs.width as usize {
            frame.render_widget(
                Line::from(span(stamp, theme.muted)).alignment(Alignment::Right),
                tabs,
            );
        }
    }
}

// ---- the list ----

/// The queue's sections, in the order a person should read them.
pub const SECTIONS: [(&str, Color); 4] = [
    ("NEEDS YOU", WARN),
    ("WORKING", LIVE),
    ("WAITING", TEXT),
    ("FINISHED", GOOD),
];

fn empty_message(app: &App) -> Vec<String> {
    let lines: &[&str] =
        if app.readiness_error && app.view == View::Queue && app.query.text.is_empty() {
            &["Unable to load the task queue.", "Press r to refresh."]
        } else if !app.query.text.is_empty() {
            return vec![
                format!("No runs match /{}", app.query.text),
                "Try phase:stalled, wf:NAME".into(),
                "or id:PREFIX. esc clears.".into(),
            ];
        } else {
            match app.view {
                View::History => &["No past attempts yet.", "Finished runs land here."],
                View::Attention => &[
                    "Nothing needs attention.",
                    "Retries and failures show up here.",
                ],
                View::Queue if app.saved => &["No runs in this snapshot."],
                View::Queue if app.can_queue() => &["No runs yet.", "Press n to queue a task."],
                View::Queue => &["No runs yet."],
            }
        };
    lines.iter().map(|s| s.to_string()).collect()
}

/// Why a run is waiting on a person, in one line.
fn reason(run: &Run) -> String {
    let source = if run.last_gate.trim().is_empty() {
        &run.tail
    } else {
        &run.last_gate
    };
    one_line(
        data::clean(source)
            .lines()
            .rfind(|l| !l.trim().is_empty())
            .unwrap_or_default(),
    )
}

/// How much of the stall allowance an active run has used, as a short bar.
fn quiet_bar(app: &App, run: &Run, now: Time) -> Line<'static> {
    const CELLS: usize = 6;
    let active = matches!(
        run.phase.as_str(),
        "running" | "gating" | "preparing" | "claiming"
    );
    let last = run.last_output_at.max(run.last_activity_at);
    if !app.alive || !active || !is_set(last) || app.stall_after.is_zero() {
        return Line::default();
    }
    let ratio = (elapsed(now, last).as_secs_f64() / app.stall_after.as_secs_f64()).min(1.0);
    let filled = ((ratio * CELLS as f64).ceil() as usize).clamp(1, CELLS);
    let color = match ratio {
        r if r >= 1.0 => BAD,
        r if r >= 0.5 => WARN,
        _ => GOOD,
    };
    Line::from(vec![
        span("━".repeat(filled), ink(color)),
        span("─".repeat(CELLS - filled), app.theme.faint),
    ])
}

fn list(app: &mut App, frame: &mut Frame, area: Rect, focused: bool, now: Time) {
    let theme = app.theme;
    let terms = filter::parse(&app.query.text);
    let name = match app.view {
        View::Queue => "Runs",
        View::Attention => "Needs attention",
        View::History => "Past attempts",
    };
    let mut block = panel(&theme, focused).title(title(name));
    if matches!(app.mode, Mode::Filtering) || !app.query.text.is_empty() {
        let cursor = if matches!(app.mode, Mode::Filtering) {
            "▏"
        } else {
            ""
        };
        block = block.title(Line::from(vec![
            span(" / ", strong(ACCENT)),
            span(format!("{}{cursor} ", app.query.text), TEXT),
            span(
                format!("{} of {} ", app.visible.len(), app.items.len()),
                theme.muted,
            ),
        ]));
    }
    let inner = block.inner(area);
    frame.render_widget(block, area);
    app.hits.list = area;
    app.hits.rows.clear();
    if app.visible.is_empty() {
        let lines: Vec<Line> = empty_message(app)
            .into_iter()
            .enumerate()
            .map(|(i, t)| {
                Line::from(span(
                    t,
                    if i == 0 {
                        Style::new().add_modifier(Modifier::BOLD)
                    } else {
                        theme.muted
                    },
                ))
            })
            .collect();
        frame.render_widget(Paragraph::new(lines), inner);
        return;
    }

    let width = inner.width as usize;
    let id_width = app
        .visible
        .iter()
        .map(|&i| app.items[i].issue_id.width())
        .max()
        .unwrap_or(0)
        .clamp(2, 14) as u16;
    let extra = width >= 68;
    let why = app.view == View::Attention && width >= 90;

    let mut counts = [0usize; 4];
    for &i in &app.visible {
        counts[app.section(&app.items[i], now)] += 1;
    }
    let mut rows: Vec<Row> = Vec::new();
    let mut map: Vec<Option<usize>> = Vec::new();
    let mut selected = 0;
    let mut last = None;
    for (at, &index) in app.visible.iter().enumerate() {
        let run = &app.items[index];
        let section = app.section(run, now);
        if app.view == View::Queue && last != Some(section) {
            last = Some(section);
            let (label, color) = SECTIONS[section];
            rows.push(Row::new(vec![Cell::from(span(
                format!("{label} {}", counts[section]),
                strong(color).add_modifier(Modifier::UNDERLINED),
            ))]));
            map.push(None);
        }
        if at == app.cursor.at {
            selected = rows.len();
        }
        let (glyph, color, word) = present(app, run, now);
        let mut name = one_line(&run.title);
        if name.is_empty() {
            name = "(untitled)".into();
        }
        let attempts = app.groups.get(&run.issue_id).map_or(0, Vec::len);
        if attempts > 1 {
            name = format!("×{attempts} {name}");
        }
        let mut status = marked(&terms, filter::PHASE, &word, ink(color));
        status
            .spans
            .insert(0, span(format!("{glyph} "), strong(color)));
        let mut cells = vec![
            Cell::from(status),
            Cell::from(marked(&terms, filter::ID, &run.issue_id, theme.muted)),
            Cell::from(marked(&terms, filter::TITLE, &name, ink(TEXT))),
        ];
        if why {
            let text = if section == 0 {
                reason(run)
            } else {
                String::new()
            };
            cells.push(Cell::from(span(text, theme.muted)));
        } else if extra {
            cells.push(Cell::from(quiet_bar(app, run, now)));
        }
        cells.push(Cell::from(
            Line::from(span(
                row_age(app, run, now),
                if word == "stalled" {
                    ink(BAD)
                } else {
                    theme.muted
                },
            ))
            .alignment(Alignment::Right),
        ));
        rows.push(Row::new(cells));
        map.push(Some(at));
    }

    let mut widths = vec![
        Constraint::Length(11),
        Constraint::Length(id_width),
        Constraint::Fill(3),
    ];
    if why {
        widths.push(Constraint::Fill(2));
    } else if extra {
        widths.push(Constraint::Length(6));
    }
    widths.push(Constraint::Length(5));
    let total = rows.len();
    let height = inner.height as usize;
    // Keep the selection in view, with its section heading when there is room.
    let mut offset = app.list_offset.min(total.saturating_sub(height));
    if selected < offset + 1 {
        offset = selected.saturating_sub(1);
    } else if selected >= offset + height {
        offset = selected + 1 - height.max(1);
    }
    app.list_offset = offset;
    let table = Table::new(rows, widths)
        .column_spacing(1)
        .row_highlight_style(theme.selected);
    let mut state = TableState::default()
        .with_offset(offset)
        .with_selected(Some(selected));
    frame.render_stateful_widget(table, inner, &mut state);
    for (line, at) in map.into_iter().skip(offset).take(height).enumerate() {
        if let Some(at) = at {
            app.hits.rows.push((inner.y + line as u16, at));
        }
    }
    if total > height {
        scrollbar(frame, area, total, height, offset, &theme);
    }
}

fn scrollbar(frame: &mut Frame, area: Rect, total: usize, page: usize, at: usize, theme: &Theme) {
    let mut state = ScrollbarState::new(total.saturating_sub(page))
        .viewport_content_length(page)
        .position(at);
    let bar = Scrollbar::new(ScrollbarOrientation::VerticalRight)
        .begin_symbol(None)
        .end_symbol(None)
        .track_symbol(Some("│"))
        .thumb_symbol("┃")
        .track_style(theme.faint)
        .thumb_style(theme.muted);
    let inside = Rect {
        y: area.y + 1,
        height: area.height.saturating_sub(2),
        ..area
    };
    frame.render_stateful_widget(bar, inside, &mut state);
}

// ---- the run ----

/// Wraps to `w` cells keeping indentation and runs of spaces, breaking at a
/// space when there is one.
fn hard_wrap(text: &str, w: usize) -> Vec<String> {
    let mut out = Vec::new();
    for mut rest in text.split('\n') {
        loop {
            let (mut used, mut cut, mut space) = (0, rest.len(), None);
            for (i, c) in rest.char_indices() {
                used += c.width().unwrap_or(0);
                if used > w {
                    cut = i;
                    break;
                }
                if c == ' ' && i > 0 {
                    space = Some(i);
                }
            }
            if cut == rest.len() {
                out.push(rest.to_string());
                break;
            }
            let at = if rest[cut..].starts_with(' ') {
                cut
            } else {
                space.unwrap_or(cut)
            };
            if at == 0 {
                break;
            }
            out.push(rest[..at].to_string());
            rest = rest[at..].trim_start_matches(' ');
        }
    }
    out
}

fn text_lines(text: &str, w: usize, style: Style) -> Vec<Line<'static>> {
    hard_wrap(text, w)
        .into_iter()
        .map(|t| Line::from(span(t, style)))
        .collect()
}

/// Agent output with tool lines marked and repeated "started" lines folded.
fn transcript(tail: &str, w: usize, theme: &Theme) -> Vec<Line<'static>> {
    let text = data::clean(&tail.replace('\t', "    "));
    let text = text.trim_matches('\n');
    if text.trim().is_empty() {
        return vec![Line::from(span("Waiting for agent output.", theme.muted))];
    }
    let mut out = Vec::new();
    let mut started = "";
    for raw in text.split('\n') {
        let (mark, body, style) = if let Some(tool) = raw.strip_prefix("tool started: ") {
            if raw == started {
                continue;
            }
            started = raw;
            (
                Some(("› ", LIVE)),
                tool,
                Style::new().add_modifier(Modifier::BOLD),
            )
        } else {
            started = "";
            match raw.strip_prefix("tool finished: ") {
                Some(t) if t.ends_with(" (error=true)") => (
                    Some(("✗ ", BAD)),
                    t.trim_end_matches(" (error=true)"),
                    ink(BAD),
                ),
                Some(t) if t.ends_with(" (error=false)") => (
                    Some(("✓ ", GOOD)),
                    t.trim_end_matches(" (error=false)"),
                    theme.muted,
                ),
                _ => (None, raw, ink(TEXT)),
            }
        };
        let indent = if mark.is_some() { 2 } else { 0 };
        for (i, piece) in hard_wrap(body, w.saturating_sub(indent))
            .into_iter()
            .enumerate()
        {
            let mut spans = Vec::new();
            if let Some((m, c)) = mark {
                spans.push(span(if i == 0 { m } else { "  " }, ink(c)));
            }
            spans.push(span(piece, style));
            out.push(Line::from(spans));
        }
    }
    out
}

/// Everything about the run that scrolls: session, attempts, gate, output.
fn run_body(app: &App, run: &Run, w: usize, now: Time) -> Vec<Line<'static>> {
    let theme = app.theme;
    let heading = |t: String| Line::from(span(t, strong(TEXT)));
    let mut body = Vec::new();
    if let Some((_, info)) = app
        .session
        .as_ref()
        .filter(|(t, _)| !run.thread.is_empty() && *t == run.thread)
    {
        body.extend(text_lines(&data::clean(info), w, theme.muted));
        body.push(Line::default());
    }
    if let Some(group) = app.groups.get(&run.issue_id).filter(|g| g.len() > 1) {
        body.push(heading(format!("{} attempts", group.len())));
        for r in group {
            let (glyph, color) = phase_ink(&r.phase);
            let mut spans = vec![span(
                format!("{glyph} #{}  {}", r.attempt, phase_word(&r.phase, false)),
                ink(color),
            )];
            if is_set(r.updated_at) {
                spans.push(span(
                    format!("  {} ago", age(elapsed(now, r.updated_at))),
                    theme.muted,
                ));
            }
            body.push(Line::from(spans));
        }
        body.push(Line::default());
    }
    if matches!(run.phase.as_str(), "ready" | "blocked") {
        let mut text = data::clean(&run.tail).trim().to_string();
        let mut style = ink(TEXT);
        if text.is_empty() {
            style = theme.muted;
            text = if run.phase == "blocked" {
                "No blocker details from the task store."
            } else {
                "Waiting for an agent."
            }
            .into();
        }
        body.extend(text_lines(&text, w, style));
        return body;
    }
    let gate = data::clean(&run.last_gate);
    if !gate.trim().is_empty() {
        body.push(Line::from(span("Last gate rejection", strong(WARN))));
        body.extend(text_lines(gate.trim(), w, ink(WARN)));
        body.push(Line::default());
    }
    body.extend(transcript(&run.tail, w, &theme));
    body
}

fn run_panel(app: &mut App, frame: &mut Frame, area: Rect, focused: bool, now: Time) {
    let theme = app.theme;
    app.hits.log = area;
    let Some(run) = app.current().cloned() else {
        let block = panel(&theme, focused).title(title("Agent output"));
        let text = if app.saved {
            "Select a run to inspect its captured output."
        } else {
            "Agent output appears here when a run starts."
        };
        frame.render_widget(Paragraph::new(span(text, theme.muted)).block(block), area);
        return;
    };
    let (glyph, color, word) = present(app, &run, now);
    let mut name = one_line(&run.title);
    if name.is_empty() {
        name = "(untitled)".into();
    }
    let room = (area.width as usize).saturating_sub(run.issue_id.width() + 8);
    let block = panel(&theme, focused).title(Line::from(vec![
        span(format!(" {} ", run.issue_id), theme.muted),
        span(format!("{} ", fit(&name, room)), strong(TEXT)),
    ]));
    let inner = block.inner(area);
    let w = inner.width as usize;

    let ready = matches!(run.phase.as_str(), "ready" | "blocked");
    let mut meta = Vec::new();
    if !ready {
        meta.push(format!("attempt {} · turn {}", run.attempt, run.turn));
    }
    for extra in [&run.workflow, &run.stage, &run.host, &run.thread] {
        if !extra.is_empty() {
            meta.push(one_line(extra));
        }
    }
    if is_set(run.wake_at) {
        meta.push(format!(
            "retry {} at {}",
            countdown(now, run.wake_at),
            run.wake_at.with_timezone(&Local).format("%H:%M:%S")
        ));
    }
    let mut head = vec![Line::from(vec![
        chip(format!("{glyph} {word}"), color),
        span(format!("  {}", meta.join(" · ")), theme.muted),
    ])];
    let roomy = inner.height >= 16;
    if roomy && !run.workspace.is_empty() {
        head.push(Line::from(vec![
            span("workspace ", theme.muted),
            span(
                fit_end(&one_line(&run.workspace), w.saturating_sub(10)),
                TEXT,
            ),
        ]));
    }
    let active = matches!(
        run.phase.as_str(),
        "running" | "gating" | "preparing" | "claiming"
    );
    let last = run.last_output_at.max(run.last_activity_at);
    let gauge = (roomy && app.alive && active && is_set(last) && !app.stall_after.is_zero())
        .then(|| elapsed(now, last));

    frame.render_widget(block, area);
    let [head_area, gauge_area, rule, body_area] = Layout::vertical([
        Constraint::Length(head.len() as u16),
        Constraint::Length(u16::from(gauge.is_some())),
        Constraint::Length(u16::from(inner.height >= 6)),
        Constraint::Min(0),
    ])
    .areas(inner);
    frame.render_widget(Paragraph::new(head), head_area);
    if let Some(quiet) = gauge {
        let ratio = (quiet.as_secs_f64() / app.stall_after.as_secs_f64()).min(1.0);
        let color = match ratio {
            r if r >= 1.0 => BAD,
            r if r >= 0.5 => WARN,
            _ => GOOD,
        };
        let label = format!(
            "quiet {} of {} before stalled",
            age(quiet),
            age(app.stall_after)
        );
        frame.render_widget(
            LineGauge::default()
                .ratio(ratio)
                .label(span(label, theme.muted))
                .filled_style(ink(color))
                .unfilled_style(theme.faint)
                .line_set(tui_kit::ratatui::symbols::line::THICK),
            gauge_area,
        );
    }
    frame.render_widget(Line::from(span("─".repeat(w), theme.faint)), rule);

    let body = run_body(app, &run, w, now);
    let page = (body_area.height as usize).max(1);
    app.page = page;
    app.max_scroll = body.len().saturating_sub(page);
    if app.follow {
        app.scroll = app.max_scroll;
    }
    app.scroll = app.scroll.min(app.max_scroll);
    let scroll = app.scroll;
    let total = body.len();
    let shown: Vec<Line> = body.into_iter().skip(scroll).take(page).collect();
    frame.render_widget(Paragraph::new(shown), body_area);
    if total > page {
        scrollbar(frame, area, total, page, scroll, &theme);
        let at = if app.follow && app.view == View::Queue && !app.saved {
            span(" following ", ink(GOOD))
        } else {
            span(
                format!(
                    " {}% · G latest ",
                    (scroll * 100).checked_div(app.max_scroll).unwrap_or(100)
                ),
                theme.muted,
            )
        };
        let w = at.content.width() as u16;
        if area.width > w + 2 {
            frame.render_widget(
                Line::from(at),
                Rect::new(area.right() - w - 2, area.bottom() - 1, w, 1),
            );
        }
    }
}

// ---- popups ----

fn input_line(input: &Input, placeholder: &str, w: usize, theme: &Theme) -> Line<'static> {
    let mut row = vec![span("› ", strong(ACCENT))];
    if input.text.is_empty() {
        row.extend([span("▏", ink(ACCENT)), span(placeholder, theme.muted)]);
    } else {
        let split = input
            .text
            .char_indices()
            .nth(input.at)
            .map_or(input.text.len(), |(i, _)| i);
        let head = fit_end(&input.text[..split], w.saturating_sub(4));
        row.extend([
            span(head, TEXT),
            span("▏", ink(ACCENT)),
            span(&input.text[split..], TEXT),
        ]);
    }
    Line::from(row)
}

/// Clears a centred box and returns its inside.
fn popup(frame: &mut Frame, theme: &Theme, name: &str, width: u16, height: usize) -> Rect {
    let area = frame.area();
    let width = width.min(area.width.saturating_sub(2)).max(1);
    let height = (height as u16 + 2)
        .min(area.height.saturating_sub(2))
        .max(1);
    let rect = Rect::new(
        area.x + (area.width.saturating_sub(width)) / 2,
        area.y + (area.height.saturating_sub(height)) / 2,
        width,
        height,
    );
    frame.render_widget(Clear, rect);
    let block = panel(theme, true).title(title(name));
    let inner = block.inner(rect);
    frame.render_widget(block, rect);
    inner
}

fn palette(
    app: &App,
    frame: &mut Frame,
    entries: &[crate::app::Entry],
    query: &Input,
    selected: usize,
) {
    let theme = app.theme;
    let matches = App::matches(entries, &query.text);
    let inner = popup(frame, &theme, "Commands", 66, entries.len() + 4);
    let w = inner.width as usize;
    let mut out = vec![
        input_line(query, "Search commands", w, &theme),
        Line::from(span("─".repeat(w), theme.faint)),
    ];
    if matches.is_empty() {
        out.push(Line::from(span("No matching commands", theme.muted)));
    }
    let room = (inner.height as usize).saturating_sub(4).max(1);
    let start = (selected + 1).saturating_sub(room);
    for (i, e) in matches.iter().enumerate().skip(start).take(room) {
        let gap = w.saturating_sub(e.label.width() + e.hint.width() + 1);
        let mut line = Line::from(vec![
            span(format!(" {}", e.label), TEXT),
            span(" ".repeat(gap), TEXT),
            span(e.hint, theme.muted),
        ]);
        if i == selected {
            line = line.patch_style(theme.selected);
        }
        out.push(line);
    }
    if let Some(e) = matches.get(selected).filter(|e| !e.desc.is_empty()) {
        out.push(Line::default());
        out.push(Line::from(span(fit(&e.desc, w), theme.muted)));
    }
    frame.render_widget(Paragraph::new(out), inner);
}

fn form(app: &App, frame: &mut Frame, form: &Form, input: &Input) {
    let theme = app.theme;
    let preview = |name: &str| {
        app.bridge
            .as_ref()
            .and_then(|b| b.hello.workflows.iter().find(|w| w.name == name))
            .map(|w| w.preview.clone())
    };
    let label = app
        .bridge
        .as_ref()
        .map(|b| b.hello.remove_label.clone())
        .unwrap_or_default();
    let (name, note, placeholder) = match form {
        Form::Queue(name) if name.is_empty() => {
            ("Queue an agent task".to_string(), None, "Task title")
        }
        Form::Queue(name) => (format!("Queue task · {name}"), preview(name), "Task title"),
        Form::Rename(_) => ("Rename task".into(), None, "Task title"),
        Form::Confirm(id) => (
            format!("{label} task"),
            Some(format!("Type {id} to confirm")),
            "Task ID",
        ),
    };
    let inner = popup(frame, &theme, &name, 70, 3);
    let w = inner.width as usize;
    let mut out = vec![input_line(input, placeholder, w, &theme)];
    if let Some(note) = note {
        out.push(Line::default());
        out.push(Line::from(span(fit(&note, w), theme.muted)));
    }
    frame.render_widget(Paragraph::new(out), inner);
}

fn activity(app: &App, frame: &mut Frame, now: Time) {
    let theme = app.theme;
    let t = tally(app, now);
    let rows = [
        ("Active", t.working, LIVE),
        ("Waiting", t.waiting, WARN),
        ("Passed", t.passed, GOOD),
        ("Failed", t.failed, BAD),
        ("Other", t.other, TEXT),
    ];
    let inner = popup(frame, &theme, "Run activity", 66, 12);
    let w = inner.width as usize;
    let total: usize = rows.iter().map(|r| r.1).sum();
    let max = rows.iter().map(|r| r.1).max().unwrap_or(0).max(1);
    let mut summary = format!("{total} total");
    let decided = t.passed + t.failed;
    if let Some(pass) = (t.passed * 100 + decided / 2).checked_div(decided) {
        summary += &format!(" · {pass}% pass");
    }
    let mut head = vec![span(summary, theme.muted)];
    if t.stalled > 0 {
        head.push(span(format!(" · ⚠ {} stalled", t.stalled), strong(BAD)));
    }
    let mut out = vec![Line::from(head), Line::default()];
    let bar = w.saturating_sub(15);
    for (label, n, color) in rows {
        out.push(Line::from(vec![
            span(format!("{label:<8} {n:>4} "), TEXT),
            span("█".repeat((n * bar).div_ceil(max)), ink(color)),
        ]));
    }
    let top = |pick: fn(&Run) -> &String| {
        let mut counts: Vec<(String, usize)> = Vec::new();
        for run in app.snapshot.runs.iter().chain(&app.snapshot.history) {
            let name = one_line(pick(run));
            if name.is_empty() {
                continue;
            }
            match counts.iter_mut().find(|c| c.0 == name) {
                Some(c) => c.1 += 1,
                None => counts.push((name, 1)),
            }
        }
        counts.sort_by(|a, b| b.1.cmp(&a.1).then(a.0.cmp(&b.0)));
        let many = counts.len();
        let text = counts
            .iter()
            .take(3)
            .map(|(n, c)| format!("{n} ({c})"))
            .collect::<Vec<_>>()
            .join(" · ");
        (many, text)
    };
    let (n, text) = top(|r| &r.workflow);
    if n > 1 {
        out.push(Line::from(span(format!("Workflows: {text}"), theme.muted)));
    }
    let (n, text) = top(|r| &r.host);
    if n > 0 {
        out.push(Line::from(span(format!("Hosts: {text}"), theme.muted)));
    }
    frame.render_widget(Paragraph::new(out), inner);
}

const RUN_KEYS: &[(&str, &str)] = &[
    ("j/↓ k/↑", "next / previous run"),
    ("u d pgup pgdn", "half page up / down"),
    ("g G", "first / last run"),
    ("enter", "open the run full screen"),
    ("tab", "switch list / output"),
    ("/", "filter runs (phase: wf: id: host: -term)"),
    ("enter esc", "apply / clear filter"),
    (
        "mouse",
        "wheel scrolls, click selects (shift+drag selects text)",
    ),
];
const DETAIL_KEYS: &[(&str, &str)] = &[
    ("j/↓ k/↑", "scroll"),
    ("u d pgup pgdn", "half page up / down"),
    ("g G", "top / bottom, latest output"),
    ("esc tab", "back to runs"),
];
const COMMON_KEYS: &[(&str, &str)] = &[
    ("1-3", "queue / attention / history"),
    ("a h", "attention / history view"),
    ("n", "create a task"),
    ("y", "copy, then y/i issue id, w workspace path, o output"),
    ("o O", "open workspace in the file manager / $EDITOR"),
    ("r", "refresh now: re-read the snapshot"),
    (": ctrl+p", "command palette"),
    ("?", "this help"),
    ("q", "back out of details, then quit"),
];

fn help_lines(app: &App, w: usize) -> Vec<Line<'static>> {
    let own = if app.focus_detail {
        DETAIL_KEYS
    } else {
        RUN_KEYS
    };
    let mut out = Vec::new();
    let key_lines = |key: &str, text: &str| {
        wrap(text, w.saturating_sub(15).max(10), 3)
            .into_iter()
            .enumerate()
            .map(|(i, piece)| {
                let key = if i == 0 { key } else { "" };
                Line::from(vec![
                    span(format!("{key:<14} "), strong(ACCENT)),
                    span(piece, TEXT),
                ])
            })
            .collect::<Vec<_>>()
    };
    for (key, text) in own.iter().chain(COMMON_KEYS) {
        if *key != "n" || app.can_queue() {
            out.extend(key_lines(key, text));
        }
    }
    out.push(Line::default());
    out.push(Line::from(span("Commands (press : to run)", strong(TEXT))));
    for e in app.commands() {
        out.extend(key_lines(e.hint, &e.label));
    }
    out
}

// ---- footer ----

fn footer(app: &App, frame: &mut Frame, area: Rect) {
    let theme = app.theme;
    if let Some(t) = &app.toast {
        let (mark, color) = if t.error {
            (" ✗ ", BAD)
        } else {
            (" ● ", WARN)
        };
        frame.render_widget(
            Line::from(vec![span(mark, strong(color)), span(&t.text, TEXT)]),
            area,
        );
        return;
    }
    let mut keys: Vec<(&str, &str)> = match &app.mode {
        Mode::Filtering => vec![("enter", "apply"), ("esc", "cancel")],
        Mode::Help { .. } => vec![("↑↓", "scroll"), ("esc", "close")],
        Mode::Activity => vec![("esc", "back"), (":", "commands")],
        Mode::Palette { .. } => vec![("↑↓", "select"), ("enter", "run"), ("esc", "close")],
        Mode::Form { .. } => vec![("enter", "confirm"), ("esc", "cancel")],
        Mode::Browse if app.focus_detail => vec![
            ("esc", "back"),
            ("j/k", "scroll"),
            ("G", "latest"),
            (":", "commands"),
            ("?", "help"),
            ("g", "top"),
        ],
        Mode::Browse => vec![
            ("enter", "open"),
            (":", "commands"),
            ("?", "help"),
            ("q", "quit"),
            ("/", "filter"),
            ("↑↓", "move"),
            ("r", "refresh"),
        ],
    };
    if app.can_queue() && matches!(app.mode, Mode::Browse) && !app.focus_detail {
        keys.insert(0, ("n", "new task"));
    }
    let position = if app.visible.is_empty() {
        "0/0 ".to_string()
    } else {
        format!("{}/{} ", app.cursor.at + 1, app.visible.len())
    };
    // Whole hints only: drop from the end until the line and position fit.
    let width = |keys: &[(&str, &str)]| {
        keys.iter()
            .map(|(k, l)| k.width() + l.width() + 4)
            .sum::<usize>()
    };
    while keys.len() > 1 && width(&keys) + position.width() + 1 > area.width as usize {
        keys.pop();
    }
    let spans: Vec<Span> = keys
        .into_iter()
        .flat_map(|(k, l)| {
            [
                span(format!(" {k} "), strong(ACCENT)),
                span(format!("{l}  "), theme.muted),
            ]
        })
        .collect();
    frame.render_widget(Line::from(spans), area);
    frame.render_widget(
        Line::from(span(position, theme.muted)).alignment(Alignment::Right),
        area,
    );
}

// ---- the screen ----

pub fn draw(app: &mut App, frame: &mut Frame) {
    let area = frame.area();
    let now = app.now();
    let theme = app.theme;
    app.hits = Default::default();
    if app.loading && !is_set(app.snapshot.updated_at) && app.upcoming.is_empty() {
        let [_, mid, _] = Layout::vertical([
            Constraint::Fill(1),
            Constraint::Length(3),
            Constraint::Fill(1),
        ])
        .areas(area);
        frame.render_widget(
            Paragraph::new(vec![
                Line::from(chip("lambe", ACCENT)),
                Line::default(),
                Line::from(span(
                    format!("{} Waiting for lambe daemon…", spin(app.frame)),
                    theme.muted,
                )),
            ])
            .alignment(Alignment::Center),
            mid,
        );
        return;
    }
    let notice = banner(app, now)
        .map(|(text, color)| {
            wrap(&text, (area.width as usize).saturating_sub(2), 2)
                .into_iter()
                .map(|t| Line::from(span(format!(" {t}"), strong(color))))
                .collect::<Vec<_>>()
        })
        .unwrap_or_default();
    let [head, warn, body, foot] = Layout::vertical([
        Constraint::Length(2),
        Constraint::Length(notice.len() as u16),
        Constraint::Min(0),
        Constraint::Length(1),
    ])
    .areas(area);
    header(app, frame, head, now);
    frame.render_widget(Paragraph::new(notice), warn);

    let focus = app.focus_detail;
    if body.width >= SPLIT_AT {
        let [left, right] =
            Layout::horizontal([Constraint::Percentage(48), Constraint::Fill(1)]).areas(body);
        // The list takes what it needs; a tall screen gives the rest to outcomes.
        let sections = if app.view == View::Queue { 4 } else { 0 };
        let wanted = (app.visible.len() + sections + 2) as u16;
        if left.height >= wanted.max(8) + 9 {
            let [top, rest] =
                Layout::vertical([Constraint::Length(wanted.max(8)), Constraint::Fill(1)])
                    .areas(left);
            list(app, frame, top, !focus, now);
            outcomes(app, frame, rest, now);
        } else {
            list(app, frame, left, !focus, now);
        }
        run_panel(app, frame, right, focus, now);
    } else if focus {
        run_panel(app, frame, body, true, now);
    } else if body.height >= 14 {
        let sections = if app.view == View::Queue { 4 } else { 0 };
        let wanted = (app.visible.len() + sections + 2) as u16;
        // The list gets what it needs while the output keeps eight rows.
        let top = wanted.clamp(6, body.height.saturating_sub(8).max(6));
        let [upper, lower] =
            Layout::vertical([Constraint::Length(top), Constraint::Fill(1)]).areas(body);
        list(app, frame, upper, true, now);
        run_panel(app, frame, lower, false, now);
    } else {
        list(app, frame, body, true, now);
    }
    footer(app, frame, foot);

    match std::mem::replace(&mut app.mode, Mode::Browse) {
        Mode::Help { scroll } => {
            let lines = help_lines(app, 66);
            let inner = popup(frame, &theme, "Keys", 70, lines.len());
            let scroll = scroll.min(lines.len().saturating_sub(inner.height as usize));
            frame.render_widget(
                Paragraph::new(lines.into_iter().skip(scroll).collect::<Vec<_>>()),
                inner,
            );
            app.mode = Mode::Help { scroll };
        }
        mode => {
            match &mode {
                Mode::Activity => activity(app, frame, now),
                Mode::Palette {
                    entries,
                    query,
                    selected,
                } => palette(app, frame, entries, query, *selected),
                Mode::Form { form: f, input } => form(app, frame, f, input),
                _ => {}
            }
            app.mode = mode;
        }
    }
    if theme.plain {
        for cell in &mut frame.buffer_mut().content {
            (cell.fg, cell.bg) = (Color::Reset, Color::Reset);
        }
    }
}
