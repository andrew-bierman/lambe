// SPDX-License-Identifier: GPL-3.0-or-later

use std::time::Duration;

use chrono::Utc;
use tui_kit::crossterm::event::{
    KeyCode, KeyEvent, KeyModifiers, MouseButton, MouseEvent, MouseEventKind,
};
use tui_kit::{Flow, snapshot};

use crate::app::{App, Mode, View, osc52};
use crate::data::*;
use crate::filter;

fn run(id: &str, title: &str, phase: &str, attempt: i64) -> Run {
    Run {
        issue_id: id.into(),
        title: title.into(),
        phase: phase.into(),
        attempt,
        last_output_at: Utc::now(),
        updated_at: Utc::now(),
        ..Run::default()
    }
}

fn demo() -> App {
    let mut quiet = run("demo-43", "Recheck the checksum", "gating", 1);
    quiet.last_output_at = Utc::now() - chrono::Duration::minutes(9);
    let snap = Snapshot {
        updated_at: Utc::now(),
        runs: vec![
            run("demo-42", "Verify the release build", "running", 1),
            quiet,
            run(
                "demo-45",
                "Validate the migration",
                "stopped: gate escalation",
                3,
            ),
        ],
        history: vec![
            run("demo-41", "Publish the changelog", "stopped: gate green", 2),
            run("demo-41", "Publish the changelog", "interrupted", 1),
        ],
        ..Snapshot::default()
    };
    let mut app = App::new(None);
    app.apply(snap, true);
    app
}

fn press(app: &mut App, keys: &str) -> Flow {
    let mut flow = Flow::Continue;
    for c in keys.chars() {
        let code = match c {
            '\n' => KeyCode::Enter,
            '\x1b' => KeyCode::Esc,
            c => KeyCode::Char(c),
        };
        flow = app.on_key(KeyEvent::new(code, KeyModifiers::NONE));
    }
    flow
}

#[test]
fn views_attention_and_history_group() {
    let mut app = demo();
    assert_eq!(app.items.len(), 3);
    press(&mut app, "2");
    let ids: Vec<_> = app.items.iter().map(|r| r.issue_id.as_str()).collect();
    assert_eq!(ids, ["demo-43", "demo-45"]);
    press(&mut app, "3");
    assert_eq!(app.view, View::History);
    assert_eq!(app.groups["demo-41"].len(), 2);
    assert_eq!(app.groups["demo-41"][0].attempt, 2);
}

#[test]
fn filter_terms_scope_and_negate() {
    let mut app = demo();
    press(&mut app, "/phase:stalled\n");
    assert_eq!(app.current().map(|r| r.issue_id.as_str()), Some("demo-43"));
    press(&mut app, "\x1b/-phase:stalled\n");
    assert_eq!(app.visible.len(), 2);
    assert!(filter::score(&filter::parse("wf:x"), &Default::default()).is_none());
}

#[test]
fn q_backs_out_of_details_before_quitting() {
    let mut app = demo();
    press(&mut app, "\n");
    assert!(app.focus_detail);
    assert_eq!(press(&mut app, "q"), Flow::Continue);
    assert_eq!(press(&mut app, "q"), Flow::Exit);
}

#[test]
fn palette_finds_commands_and_saved_data_is_read_only() {
    let mut app = demo();
    app.saved = true;
    assert!(
        !app.commands()
            .iter()
            .any(|e| e.label.starts_with("Copy issue"))
    );
    press(&mut app, ":activity\n");
    assert!(matches!(app.mode, Mode::Activity));
}

#[test]
fn outside_text_cannot_steer_the_terminal() {
    assert_eq!(
        clean("a\x1b[31mb\x1b]0;t\x07c\u{202e}d\r\ne\u{200d}"),
        "abcd\ne\u{200d}"
    );
    assert_eq!(osc52("hi", false), "\x1b]52;c;aGk=\x07");
    assert!(osc52("hi", true).starts_with("\x1bPtmux;\x1b\x1b]52"));
}

#[test]
fn saved_snapshots_have_the_go_limits() {
    let ok = br#"{"UpdatedAt":"2026-12-06T16:30:00Z","Runs":[{"IssueID":"a","WakeAt":"0001-01-01T00:00:00Z"}],"History":null}"#;
    let (snap, alive) = parse_saved(ok).expect("parses");
    assert!(alive && snap.runs.len() == 1 && !is_set(snap.runs[0].wake_at));
    assert!(parse_saved(b"{}").is_err());
    assert!(parse_saved(br#"{"Runs":[{"IssueID":" "}]}"#).is_err());
}

#[test]
fn ages_read_like_the_go_ones() {
    assert_eq!(age(Duration::from_secs(47 * 3600)), "47h");
}

#[test]
fn draws_at_every_size() {
    for (w, h) in [(80, 24), (160, 45), (40, 12), (20, 4), (1, 1), (76, 7)] {
        let mut app = demo();
        for keys in [
            "",
            "\n",
            "\x1b?",
            "\x1b:",
            "\x1b:activity\n",
            "\x1b3",
            "/zzz",
        ] {
            press(&mut app, keys);
            snapshot::text(&mut app, w, h);
        }
    }
    let mut app = demo();
    let wide = snapshot::text(&mut app, 160, 45);
    assert!(wide.contains("Verify the release build") && wide.contains("demo-43"));
    assert!(wide.contains("stalled"), "{wide}");
}

#[test]
fn a_dead_engine_is_reported() {
    use std::os::unix::fs::PermissionsExt;
    let engine = std::env::temp_dir().join(format!("lambe-fake-engine-{}", std::process::id()));
    std::fs::write(&engine, "#!/bin/sh\necho '{\"bridge\":1,\"queue\":true}'\n").expect("write");
    std::fs::set_permissions(&engine, std::fs::Permissions::from_mode(0o755)).expect("chmod");
    let bridge = crate::bridge::Bridge::start(engine.to_str().expect("path"), &[]);
    let mut app = App::new(Some(bridge.expect("starts")));
    for _ in 0..200 {
        app.poll();
        if app.bridge.is_none() {
            break;
        }
        std::thread::sleep(Duration::from_millis(10));
    }
    std::fs::remove_file(engine).expect("remove");
    assert!(app.error.is_some() && !app.can_queue());
}

#[test]
fn queue_is_grouped_with_what_needs_you_first() {
    let app = demo();
    let ids: Vec<_> = app
        .visible
        .iter()
        .map(|&i| app.items[i].issue_id.as_str())
        .collect();
    assert_eq!(ids, ["demo-43", "demo-45", "demo-42"]);
}

#[test]
fn ids_and_status_words_show_at_80_columns() {
    let mut app = demo();
    let narrow = snapshot::text(&mut app, 80, 24);
    for want in [
        "demo-42",
        "demo-43",
        "demo-45",
        "running",
        "stalled",
        "escalated",
        "NEEDS YOU 2",
        "WORKING 1",
    ] {
        assert!(narrow.contains(want), "{want} missing:\n{narrow}");
    }
}

#[test]
fn the_mouse_selects_scrolls_and_switches_tabs() {
    let mut app = demo();
    snapshot::text(&mut app, 160, 45);
    let at = |kind, column, row| MouseEvent {
        kind,
        column,
        row,
        modifiers: KeyModifiers::NONE,
    };
    let click = MouseEventKind::Down(MouseButton::Left);
    let (row, index) = app.hits.rows[1];
    app.on_mouse(at(click, app.hits.list.x + 3, row));
    assert_eq!(app.cursor.at, index);
    app.on_mouse(at(MouseEventKind::ScrollDown, app.hits.list.x + 3, row));
    assert_eq!(app.cursor.at, index + 1);
    let tab = app.hits.tabs[2].1;
    app.on_mouse(at(click, tab.x + 1, tab.y));
    assert_eq!(app.view, View::History);
}
