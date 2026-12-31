// SPDX-License-Identifier: GPL-3.0-or-later

//! Draws the app with the shared kit: run list on the left, the run on the right.

use std::time::Duration;

use chrono::Local;
use tui_kit::ratatui::Frame;
use tui_kit::ratatui::style::{Color, Modifier};
use tui_kit::ratatui::text::Span;
use tui_kit::*;
use unicode_width::{UnicodeWidthChar, UnicodeWidthStr};

use crate::app::{App, Form, Input, Mode, View};
use crate::data::{self, *};
use crate::filter;

const STALE_AFTER: Duration = Duration::from_secs(90);
const WEDGED_AFTER: Duration = Duration::from_secs(150);

fn ink(phase: &str) -> (&'static str, Color) {
    match phase {
        "running" => ("▶", BLUE),
        "ready" => ("◇", GREEN),
        "blocked" => ("!", AMBER),
        "gating" | "preparing" | "claiming" => ("◉", BLUE),
        "stopped: gate green" => ("✓", GREEN),
        CLOSED_EXTERNALLY => ("◌", MUTED),
        p if p.starts_with("stopped:") => ("✗", RED),
        "retry" | "deferred" | "interrupted" => ("↻", AMBER),
        _ => ("○", MUTED),
    }
}

/// Glyph, colour and word of a run. An active phase of a stopped daemon reads
/// `(running)`, dim: saying it is running would be a lie.
fn present(app: &App, run: &Run, now: Time) -> (&'static str, Color, String) {
    let stalled = app.alive && !silent_for(run, now, app.stall_after).is_zero();
    let (mut glyph, mut color) = ink(&run.phase);
    let mut word = phase_word(&run.phase, stalled);
    if stalled {
        (glyph, color) = ("⚠", RED);
    } else if !app.alive && is_active(&run.phase) {
        (glyph, color, word) = ("◌", FAINT, format!("({word})"));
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
fn marked(
    terms: &[filter::Term],
    field: usize,
    text: &str,
    color: Color,
    strong: bool,
) -> Vec<Span<'static>> {
    filter::mark(terms, field, text)
        .into_iter()
        .map(|(piece, hit)| {
            let mut span = if hit {
                bold(piece, PINK)
            } else if strong {
                bold(piece, color)
            } else {
                seg(piece, color)
            };
            if hit {
                span.style = span.style.add_modifier(Modifier::UNDERLINED);
            }
            span
        })
        .collect()
}

fn pad(s: &str, w: usize) -> String {
    let s = fit(s, w);
    let gap = w.saturating_sub(s.width());
    s + &" ".repeat(gap)
}

/// One run in the list. `w` decides which columns fit.
fn run_row(
    app: &App,
    terms: &[filter::Term],
    run: &Run,
    w: usize,
    selected: bool,
    now: Time,
) -> Row {
    let (glyph, color, word) = present(app, run, now);
    let mut title = one_line(&run.title);
    if title.is_empty() {
        title = "(untitled)".into();
    }
    let mut right = Vec::new();
    let attempts = app.groups.get(&run.issue_id).map_or(0, Vec::len);
    if attempts > 1 {
        right.push(seg(format!("×{attempts} "), FAINT));
    }
    // The glyph says "running"; every other state also says so in words.
    if w >= 60 || !matches!(run.phase.as_str(), "running" | "ready") || word == "stalled" {
        right.extend(marked(terms, filter::PHASE, &word, color, false));
        right.push(seg(" ", FAINT));
    }
    let when = row_age(app, run, now);
    let when_color = if word == "stalled" { RED } else { FAINT };
    if !when.is_empty() {
        right.push(seg(format!("{when} "), when_color));
    }
    let used: usize = right.iter().map(|s| s.content.width()).sum();
    let mut left = vec![bold(glyph, color), seg(" ", TEXT)];
    let id_width = app
        .visible
        .iter()
        .map(|&i| app.items[i].issue_id.width())
        .max()
        .unwrap_or(0)
        .min(14);
    if w >= 40 {
        left.extend(marked(
            terms,
            filter::ID,
            &pad(&run.issue_id, id_width),
            MUTED,
            selected,
        ));
        left.push(seg(" ", TEXT));
    }
    let taken: usize = left.iter().map(|s| s.content.width()).sum::<usize>() + 1;
    // Keep the state on screen: the title gives way before the right column does.
    let room = w.saturating_sub(taken + used + 1).max(8);
    left.extend(marked(
        terms,
        filter::TITLE,
        &fit(&title, room),
        TEXT,
        selected,
    ));
    selectable(Row::new(left).right(right), selected)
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
        make("◌", "snapshot", MUTED, None, true)
    } else if app.error.is_some() {
        make("✖", "unreadable", RED, updated, false)
    } else if app.missing {
        make("○", "no data", MUTED, updated, false)
    } else if !is_set(app.snapshot.updated_at) {
        make("○", "waiting", MUTED, None, true)
    } else if !app.alive {
        make("■", "stopped", RED, updated, false)
    } else {
        match since(app.snapshot.tick_at) {
            Some(a) if a >= WEDGED_AFTER => make("▲", "wedged", RED, Some(a), false),
            Some(a) if a >= STALE_AFTER => make("▲", "stale", AMBER, Some(a), false),
            _ => make("●", "running", GREEN, None, true),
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
                return None;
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
            return Some((parts.join(" · "), AMBER));
        }
    };
    let color = if h.word == "stale" { AMBER } else { h.color };
    Some((text, color))
}

/// Active, waiting and stalled runs of a live daemon.
fn counts(app: &App, now: Time) -> (usize, usize, usize) {
    let (mut active, mut waiting, mut stalled) = (0, 0, 0);
    for run in app.snapshot.runs.iter().filter(|_| app.alive) {
        stalled += usize::from(!silent_for(run, now, app.stall_after).is_zero());
        match run.phase.as_str() {
            "running" | "claiming" | "preparing" | "gating" => active += 1,
            "queued" | "retry" | "deferred" | "interrupted" => waiting += 1,
            _ => {}
        }
    }
    (active, waiting, stalled)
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

fn tabs(app: &App, w: usize) -> Row {
    let list = [
        (View::Queue, "Queue", "Queue"),
        (View::Attention, "Attention", "Attn"),
        (View::History, "History", "Hist"),
    ];
    let counts = list.map(|(v, ..)| app.runs_for(v).len());
    let labels = |tier: usize| {
        list.iter()
            .zip(counts)
            .enumerate()
            .map(|(i, ((view, long, short), n))| {
                let text = match tier {
                    0 => format!("{} {long} {n}", i + 1),
                    1 => format!("{} {short} {n}", i + 1),
                    // The number keys are in the footer and help.
                    _ => format!("{short} {n}"),
                };
                (*view, text)
            })
            .collect::<Vec<_>>()
    };
    // A leading space, then each label padded by one cell on both sides.
    let width = |l: &[(View, String)]| 1 + l.iter().map(|(_, t)| t.width() + 2).sum::<usize>();
    let fitted = (0..2)
        .map(labels)
        .find(|l| width(l) <= w)
        .unwrap_or_else(|| labels(2));
    let mut spans = vec![seg(" ", TEXT)];
    for (i, (view, text)) in fitted.into_iter().enumerate() {
        if view == app.view {
            spans.push(chip(text, PINK, SELECTED));
        } else {
            let alarm = view == View::Attention && counts[i] > 0;
            spans.push(seg(format!(" {text} "), if alarm { AMBER } else { FAINT }));
        }
    }
    Row::new(spans)
}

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

fn sidebar(app: &App, w: usize, now: Time) -> Sidebar {
    let h = health(app, now);
    let mut label = format!("{} {}", h.glyph, h.word);
    if let Some(a) = h.age.filter(|_| !h.ok) {
        label = format!("{label} {}", age(a));
    }
    let (active, waiting, stalled) = counts(app, now);
    let tally = format!("{active} active · {waiting} waiting");
    let alarm = (stalled > 0).then(|| format!("⚠ {stalled} stalled"));
    let fits = alarm
        .as_ref()
        .is_none_or(|a| tally.width() + a.width() + 4 <= w);
    let mut header = vec![
        Row::new(vec![bold(" ✱ ", PINK), bold("lambe", TEXT)])
            .right(vec![bold(format!("{label} "), h.color)]),
    ];
    let mut first = vec![seg(" ", TEXT), seg(tally, MUTED)];
    match alarm {
        Some(a) if fits => first.push(bold(format!("  {a}"), RED)),
        // The warning goes first, so it is never the part that gets cut.
        Some(a) => header.push(line(bold(format!(" {a}"), RED))),
        None => {}
    }
    header.push(Row::new(first));
    if app.combined() {
        let waiting = app
            .snapshot
            .stores
            .iter()
            .filter(|s| s.state == "waiting")
            .count();
        let mut text = format!(" {} stores", app.snapshot.stores.len());
        if waiting > 0 {
            text += &format!(" · {waiting} waiting for a slot");
        }
        let trouble = store_trouble(app);
        let color = if trouble.is_empty() { FAINT } else { AMBER };
        if !trouble.is_empty() {
            text += &format!(" · {trouble}");
        }
        header.push(line(seg(text, color)));
    }
    if app.readiness_error && app.view != View::History {
        header.push(line(seg(" Queue unavailable", AMBER)));
    }
    if let Some((text, color)) = banner(app, now) {
        header.extend(
            wrap(&text, w.saturating_sub(2), 3)
                .into_iter()
                .map(|t| line(bold(format!(" {t}"), color))),
        );
    }
    header.push(blank());
    header.push(tabs(app, w));
    header.push(blank());

    let terms = filter::parse(&app.query.text);
    let mut body: Vec<Row> = app
        .visible
        .iter()
        .enumerate()
        .map(|(i, &at)| run_row(app, &terms, &app.items[at], w, i == app.cursor.at, now))
        .collect();
    if body.is_empty() {
        for (i, text) in empty_message(app).into_iter().enumerate() {
            body.push(line(if i == 0 {
                bold(format!(" {text}"), TEXT)
            } else {
                seg(format!(" {text}"), FAINT)
            }));
        }
    }

    let mut footer = Vec::new();
    let filtering = matches!(app.mode, Mode::Filtering);
    if filtering || !app.query.text.is_empty() {
        let mut row = vec![bold(" / ", PINK), seg(&app.query.text, TEXT)];
        if filtering {
            row.push(seg("▏", PINK));
        }
        let count = format!("{} of {} ", app.visible.len(), app.items.len());
        footer.push(Row::new(row).right(vec![seg(count, FAINT)]));
    } else {
        footer.push(blank());
    }
    let mut context = if app.saved {
        String::new()
    } else {
        app.host.clone()
    };
    let wf = workflows(app);
    if !wf.is_empty() {
        if !context.is_empty() {
            context += " · ";
        }
        context += &wf;
    }
    footer.push(line(seg(format!(" {context}"), MUTED)));
    footer.push(line(seg(
        if is_set(app.snapshot.updated_at) {
            format!(
                " updated {}",
                app.snapshot
                    .updated_at
                    .with_timezone(&Local)
                    .format("%H:%M:%S")
            )
        } else {
            " waiting for the lambe daemon".into()
        },
        FAINT,
    )));
    Sidebar {
        header,
        body,
        selected: app.cursor.at,
        footer,
    }
}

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

fn text_rows(text: &str, w: usize, color: Color) -> Vec<Row> {
    hard_wrap(text, w)
        .into_iter()
        .map(|t| line(seg(t, color)))
        .collect()
}

/// Agent output with tool lines marked and repeated "started" lines folded.
fn transcript(tail: &str, w: usize) -> Vec<Row> {
    let text = data::clean(&tail.replace('\t', "    "));
    let text = text.trim_matches('\n');
    if text.trim().is_empty() {
        return vec![line(seg("Waiting for agent output.", FAINT))];
    }
    let mut out = Vec::new();
    let mut started = "";
    for raw in text.split('\n') {
        let (mark, body, color) = if let Some(tool) = raw.strip_prefix("tool started: ") {
            if raw == started {
                continue;
            }
            started = raw;
            (Some(("› ", BLUE)), tool, TEXT)
        } else {
            started = "";
            match raw.strip_prefix("tool finished: ") {
                Some(t) if t.ends_with(" (error=true)") => {
                    (Some(("✕ ", RED)), t.trim_end_matches(" (error=true)"), TEXT)
                }
                Some(t) if t.ends_with(" (error=false)") => (
                    Some(("✓ ", FAINT)),
                    t.trim_end_matches(" (error=false)"),
                    FAINT,
                ),
                _ => (None, raw, TEXT),
            }
        };
        for (i, piece) in hard_wrap(body, w.saturating_sub(if mark.is_some() { 2 } else { 0 }))
            .into_iter()
            .enumerate()
        {
            let mut spans = Vec::new();
            if let Some((m, c)) = mark {
                spans.push(seg(if i == 0 { m } else { "  " }, c));
            }
            spans.push(seg(piece, color));
            out.push(Row::new(spans));
        }
    }
    out
}

/// The pinned head and the scrolling body of the selected run.
fn run_detail(app: &App, w: usize, now: Time) -> (Vec<Row>, Vec<Row>) {
    let Some(run) = app.current() else {
        let text = if app.saved {
            "Select a run to inspect its captured output."
        } else {
            "Agent output appears here when a run starts."
        };
        return (Vec::new(), text_rows(text, w, FAINT));
    };
    let (glyph, color, word) = present(app, run, now);
    let silent = silent_for(run, now, app.stall_after);
    let timing = if is_set(run.wake_at) {
        format!("retry {}", countdown(now, run.wake_at))
    } else if app.alive && !silent.is_zero() {
        format!("silent {}", short_age(silent))
    } else if app.alive && is_set(run.last_output_at) && run.phase == "running" {
        format!("output {} ago", age(elapsed(now, run.last_output_at)))
    } else {
        String::new()
    };
    let mut title = one_line(&run.title);
    if title.is_empty() {
        title = "(untitled)".into();
    }
    let ready = matches!(run.phase.as_str(), "ready" | "blocked");
    let mut meta = one_line(&run.issue_id).to_string();
    if !ready {
        meta += &format!(" · attempt {} · turn {}", run.attempt, run.turn);
    }
    for extra in [&run.workflow, &run.thread] {
        if !extra.is_empty() {
            meta += &format!(" · {}", one_line(extra));
        }
    }
    let head = vec![
        line(bold(title, TEXT)),
        Row::new(vec![
            chip(format!("{glyph} {word}"), color, RAISED),
            seg(format!("  {timing}"), MUTED),
        ]),
        line(seg(meta, FAINT)),
        rule(w),
    ];

    let mut body = Vec::new();
    if let Some((_, info)) = app
        .session
        .as_ref()
        .filter(|(t, _)| !run.thread.is_empty() && *t == run.thread)
    {
        body.extend(text_rows(&data::clean(info), w, MUTED));
        body.push(blank());
    }
    if let Some(group) = app.groups.get(&run.issue_id).filter(|g| g.len() > 1) {
        body.push(section(&format!("{} attempts", group.len())));
        for r in group {
            let (glyph, color) = ink(&r.phase);
            let mut spans = vec![
                seg(format!("{glyph} #{}  ", r.attempt), color),
                seg(phase_word(&r.phase, false), color),
            ];
            if is_set(r.updated_at) {
                spans.push(seg(
                    format!("  {} ago", age(elapsed(now, r.updated_at))),
                    FAINT,
                ));
            }
            body.push(Row::new(spans));
        }
        body.push(blank());
    }
    if ready {
        let mut text = data::clean(&run.tail).trim().to_string();
        let color = if text.is_empty() { FAINT } else { TEXT };
        if text.is_empty() {
            text = if run.phase == "blocked" {
                "No blocker details from the task store."
            } else {
                "Waiting for an agent."
            }
            .into();
        }
        body.extend(text_rows(&text, w, color));
        return (head, body);
    }
    let gate = data::clean(&run.last_gate);
    if !gate.trim().is_empty() {
        body.push(line(bold("Last gate rejection", AMBER)));
        body.extend(text_rows(gate.trim(), w, TEXT));
        body.push(blank());
    }
    let mut fields = Vec::new();
    let wake = run
        .wake_at
        .with_timezone(&Local)
        .to_rfc3339_opts(chrono::SecondsFormat::Secs, true);
    for (name, value) in [
        ("Host", &run.host),
        ("Stage", &run.stage),
        ("Workspace", &run.workspace),
    ] {
        if !value.is_empty() {
            fields.push(field(name, seg(one_line(value), TEXT)));
        }
    }
    if is_set(run.wake_at) {
        fields.push(field("Wake at", seg(wake, TEXT)));
    }
    if !fields.is_empty() {
        body.extend(fields);
        body.push(blank());
    }
    body.push(section("Agent output"));
    body.extend(transcript(&run.tail, w));
    (head, body)
}

fn input_row(input: &Input, placeholder: &str, w: usize) -> Row {
    let mut row = vec![bold("› ", PINK)];
    if input.text.is_empty() {
        row.extend([seg("▏", PINK), seg(placeholder, FAINT)]);
    } else {
        let split = input
            .text
            .char_indices()
            .nth(input.at)
            .map_or(input.text.len(), |(i, _)| i);
        let head = fit_end(&input.text[..split], w.saturating_sub(4));
        row.extend([
            seg(head, TEXT),
            seg("▏", PINK),
            seg(&input.text[split..], TEXT),
        ]);
    }
    Row::new(row)
}

fn palette(
    entries: &[crate::app::Entry],
    query: &Input,
    selected: usize,
    w: usize,
    h: usize,
) -> Vec<Row> {
    let matches = App::matches(entries, &query.text);
    let mut out = vec![
        line(bold("Commands", TEXT)),
        input_row(query, "Search commands", w),
        rule(w),
    ];
    if matches.is_empty() {
        out.push(line(seg("No matching commands", FAINT)));
    }
    let room = h.saturating_sub(5).max(1);
    let start = (selected + 1).saturating_sub(room);
    for (i, e) in matches.iter().enumerate().skip(start).take(room) {
        let color = if i == selected { PINK } else { TEXT };
        let row = Row::new(vec![seg(e.label.clone(), color)])
            .right(vec![seg(format!("{} ", e.hint), FAINT)]);
        out.push(selectable(row, i == selected));
    }
    if let Some(e) = matches.get(selected).filter(|e| !e.desc.is_empty()) {
        out.push(blank());
        out.push(line(seg(e.desc.clone(), MUTED)));
    }
    out
}

fn form(app: &App, form: &Form, input: &Input, w: usize) -> Vec<Row> {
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
    let (title, note, placeholder) = match form {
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
    let mut out = vec![
        line(bold(title, TEXT)),
        rule(w),
        input_row(input, placeholder, w),
    ];
    if let Some(note) = note {
        out.push(line(seg(note, MUTED)));
    }
    out
}

fn activity(app: &App, w: usize, now: Time) -> Vec<Row> {
    let mut rows = [
        ("Active", 0usize, BLUE),
        ("Waiting", 0, AMBER),
        ("Passed", 0, GREEN),
        ("Failed", 0, RED),
        ("Other", 0, MUTED),
    ];
    let mut stalled = 0;
    let (mut wfs, mut hosts) = (Vec::new(), Vec::new());
    let live = app.snapshot.runs.iter().map(|r| (r, !app.alive));
    for (run, historical) in live.chain(app.snapshot.history.iter().map(|r| (r, true))) {
        if !historical && app.alive && !silent_for(run, now, app.stall_after).is_zero() {
            stalled += 1;
        }
        wfs.push(one_line(&run.workflow));
        hosts.push(one_line(&run.host));
        let i = match run.phase.as_str() {
            "stopped: gate green" => 2,
            "stopped: gate red" | "stopped: gate escalation" => 3,
            "running" | "gating" | "preparing" | "claiming" if !historical => 0,
            "retry" | "queued" | "deferred" | "interrupted" if !historical => 1,
            _ => 4,
        };
        rows[i].1 += 1;
    }
    let total: usize = rows.iter().map(|r| r.1).sum();
    let max = rows.iter().map(|r| r.1).max().unwrap_or(0).max(1);
    let mut summary = format!("{total} total");
    let decided = rows[2].1 + rows[3].1;
    if let Some(pass) = (rows[2].1 * 100 + decided / 2).checked_div(decided) {
        summary += &format!(" · {pass}% pass");
    }
    let mut head = vec![seg(summary, MUTED)];
    if stalled > 0 {
        head.push(bold(format!(" · ⚠ {stalled} stalled"), RED));
    }
    let mut out = vec![
        line(bold("Run activity", TEXT)),
        rule(w),
        Row::new(head),
        blank(),
    ];
    let bar = w.saturating_sub(15);
    for (label, n, color) in rows {
        out.push(Row::new(vec![
            seg(format!("{label:<8} {n:>4} "), TEXT),
            seg("━".repeat((n * bar).div_ceil(max)), color),
        ]));
    }
    let top = |names: &[String]| {
        let mut counts: Vec<(&str, usize)> = Vec::new();
        for name in names.iter().filter(|n| !n.is_empty()) {
            match counts.iter_mut().find(|c| c.0 == name) {
                Some(c) => c.1 += 1,
                None => counts.push((name, 1)),
            }
        }
        counts.sort_by(|a, b| b.1.cmp(&a.1).then(a.0.cmp(b.0)));
        let many = counts.len();
        (
            many,
            counts
                .iter()
                .take(3)
                .map(|(n, c)| format!("{n} ({c})"))
                .collect::<Vec<_>>()
                .join(" · "),
        )
    };
    let (n, text) = top(&wfs);
    if n > 1 {
        out.extend([blank(), line(seg(format!("Workflows: {text}"), MUTED))]);
    }
    let (n, text) = top(&hosts);
    if n > 0 {
        out.push(line(seg(format!("Hosts: {text}"), MUTED)));
    }
    out
}

const RUN_KEYS: &[(&str, &str)] = &[
    ("j/↓ k/↑", "next / previous run"),
    ("u d pgup pgdn", "half page up / down"),
    ("g G", "first / last run"),
    ("enter", "open details"),
    ("tab", "switch list / details"),
    ("/", "filter runs (phase: wf: id: host: -term)"),
    ("enter esc", "apply / clear filter"),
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

fn help_rows(app: &App, w: usize) -> Vec<Row> {
    let own = if app.focus_detail {
        DETAIL_KEYS
    } else {
        RUN_KEYS
    };
    let mut out = vec![line(bold("Keys", TEXT)), rule(w)];
    let key_row = |key: &str, text: &str| {
        let mut rows = Vec::new();
        for (i, piece) in wrap(text, w.saturating_sub(15).max(10), 3)
            .into_iter()
            .enumerate()
        {
            let key = if i == 0 { key } else { "" };
            rows.push(Row::new(vec![
                bold(format!("{key:<14} "), PINK),
                seg(piece, TEXT),
            ]));
        }
        rows
    };
    for (key, text) in own.iter().chain(COMMON_KEYS) {
        if *key != "n" || app.can_queue() {
            out.extend(key_row(key, text));
        }
    }
    out.extend([blank(), section("Commands (press : to run)")]);
    for e in app.commands() {
        out.extend(key_row(e.hint, &e.label));
    }
    out
}

fn footer_row(app: &App, area_width: usize) -> Row {
    let position = if app.visible.is_empty() {
        "0/0".to_string()
    } else {
        format!("{}/{}", app.cursor.at + 1, app.visible.len())
    };
    let status = if !app.focus_detail {
        position
    } else if app.follow && !app.saved && app.view == View::Queue {
        "following".into()
    } else {
        format!(
            "scroll {}%",
            (app.scroll.min(app.max_scroll) * 100)
                .checked_div(app.max_scroll)
                .unwrap_or(100)
        )
    };
    let right = vec![seg(format!("{status} "), FAINT)];
    if let Some(t) = &app.toast {
        let (mark, color) = if t.error {
            (" ✗ ", RED)
        } else {
            (" ! ", AMBER)
        };
        return Row::new(vec![bold(mark, color), seg(&t.text, TEXT)]).right(right);
    }
    let mut keys: Vec<(&'static str, &'static str)> = match &app.mode {
        Mode::Filtering => vec![("enter", "apply"), ("esc", "cancel")],
        Mode::Help { .. } => vec![("↑↓", "scroll"), ("esc", "close")],
        Mode::Activity => vec![("esc", "back"), (":", "commands")],
        Mode::Palette { .. } => vec![("↑↓", "select"), ("enter", "run"), ("esc", "close")],
        Mode::Form { .. } => vec![("enter", "confirm"), ("esc", "cancel")],
        Mode::Browse if app.focus_detail => vec![
            ("esc", "back"),
            ("G", "latest"),
            (":", "cmd"),
            ("?", "help"),
            ("j/k", "scroll"),
            ("g", "top"),
            ("r", "refresh"),
        ],
        Mode::Browse => vec![
            ("enter", "open"),
            (":", "cmd"),
            ("?", "help"),
            ("q", "quit"),
            ("1-3", "views"),
            ("/", "filter"),
            ("↑↓", "move"),
            ("r", "refresh"),
        ],
    };
    if app.can_queue() && matches!(app.mode, Mode::Browse) && !app.focus_detail {
        keys.insert(0, ("n", "new task"));
    }
    // Whole hints only: drop from the end until the line and position fit.
    let width = |keys: &[(&str, &str)]| {
        keys.iter()
            .map(|(k, l)| k.width() + l.width() + 4)
            .sum::<usize>()
    };
    while keys.len() > 1 && width(&keys) + status.width() + 3 > area_width {
        keys.pop();
    }
    let bindings: Vec<Binding<()>> = keys
        .iter()
        .map(|&(show, short)| Binding {
            action: (),
            keys: &[],
            show,
            short,
            help: "",
        })
        .collect();
    tui_kit::footer(&bindings, right)
}

pub fn draw(app: &mut App, frame: &mut Frame) {
    let area = frame.area();
    let now = app.now();
    let narrow = is_narrow(area.width);
    if app.loading && !is_set(app.snapshot.updated_at) && app.upcoming.is_empty() {
        layout::splash(
            frame,
            vec![
                line(bold("✱ lambe", PINK)),
                blank(),
                line(seg(
                    format!("{} Waiting for lambe daemon…", spin(app.frame)),
                    MUTED,
                )),
            ],
        );
        return;
    }
    let list_width = if narrow {
        area.width
    } else {
        sidebar_width(area.width)
    } as usize;
    let w = Screen::width(area.width);
    // The kit leaves one blank row above the detail pane.
    let room = Screen::body_height(area.height).saturating_sub(1);
    let mut detail = Vec::new();
    if narrow
        && app.focus_detail
        && let Some((text, color)) = banner(app, now)
    {
        detail.extend(wrap(&text, w, 2).into_iter().map(|t| line(bold(t, color))));
    }
    let mut show_detail = app.focus_detail;
    match &app.mode {
        Mode::Help { scroll } => {
            let rows = help_rows(app, w);
            let scroll = (*scroll).min(rows.len().saturating_sub(room));
            detail.extend(rows.into_iter().skip(scroll).take(room));
            app.mode = Mode::Help { scroll };
            show_detail = true;
        }
        Mode::Activity => {
            detail.extend(activity(app, w, now));
            show_detail = true;
        }
        Mode::Palette {
            entries,
            query,
            selected,
        } => {
            detail.extend(palette(entries, query, *selected, w, room));
            show_detail = true;
        }
        Mode::Form { form: f, input } => {
            detail.extend(form(app, f, input, w));
            show_detail = true;
        }
        _ => {
            let (head, body) = run_detail(app, w, now);
            let mut head = head;
            if room < 10 {
                head.truncate(1);
            }
            detail.extend(head);
            let page = room.saturating_sub(detail.len()).max(1);
            app.page = page;
            app.max_scroll = body.len().saturating_sub(page);
            if app.follow {
                app.scroll = app.max_scroll;
            }
            app.scroll = app.scroll.min(app.max_scroll);
            detail.extend(body.into_iter().skip(app.scroll).take(page));
        }
    }
    let screen = Screen {
        sidebar: sidebar(app, list_width, now),
        detail,
        footer: footer_row(app, area.width as usize),
        show_detail,
        scroll: 0,
    };
    screen.draw(frame);
    if app.no_color {
        theme::to_terminal_colors(frame.buffer_mut());
        for cell in &mut frame.buffer_mut().content {
            cell.fg = Color::Reset;
        }
    }
}
