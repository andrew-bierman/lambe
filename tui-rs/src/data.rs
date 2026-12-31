// SPDX-License-Identifier: GPL-3.0-or-later

//! The live snapshot and the rules for reading it, ported from
//! internal/daemon and internal/surface/tui.

use std::collections::HashMap;
use std::time::Duration;

use chrono::{DateTime, Datelike, Utc};
use serde::{Deserialize, Deserializer};

pub type Time = DateTime<Utc>;

/// Go's zero time, which is how "never" is spelled on the wire.
pub fn never() -> Time {
    DateTime::from_naive_utc_and_offset(
        chrono::NaiveDate::from_ymd_opt(1, 1, 1)
            .and_then(|d| d.and_hms_opt(0, 0, 0))
            .unwrap_or_default(),
        Utc,
    )
}

pub fn is_set(t: Time) -> bool {
    t.year() > 1
}

fn time<'de, D: Deserializer<'de>>(d: D) -> Result<Time, D::Error> {
    Ok(Option::<Time>::deserialize(d)?.unwrap_or_else(never))
}

/// Field for field `daemon.LiveRun`.
#[derive(Deserialize, Clone, PartialEq, Debug)]
#[serde(default, rename_all = "PascalCase")]
pub struct Run {
    #[serde(rename = "IssueID")]
    pub issue_id: String,
    pub title: String,
    pub phase: String,
    pub attempt: i64,
    pub turn: i64,
    pub thread: String,
    pub workspace: String,
    #[serde(deserialize_with = "time")]
    pub wake_at: Time,
    pub last_gate: String,
    pub workflow: String,
    pub host: String,
    pub stage: String,
    #[serde(deserialize_with = "time")]
    pub updated_at: Time,
    pub tail: String,
    #[serde(deserialize_with = "time")]
    pub last_output_at: Time,
    #[serde(deserialize_with = "time")]
    pub last_activity_at: Time,
}

impl Default for Run {
    fn default() -> Self {
        Run {
            issue_id: String::new(),
            title: String::new(),
            phase: String::new(),
            attempt: 0,
            turn: 0,
            thread: String::new(),
            workspace: String::new(),
            wake_at: never(),
            last_gate: String::new(),
            workflow: String::new(),
            host: String::new(),
            stage: String::new(),
            updated_at: never(),
            tail: String::new(),
            last_output_at: never(),
            last_activity_at: never(),
        }
    }
}

#[derive(Deserialize, Clone, PartialEq, Debug, Default)]
#[serde(default, rename_all = "PascalCase")]
pub struct Store {
    pub name: String,
    pub state: String,
    pub error: String,
}

#[derive(Deserialize, Clone, PartialEq, Debug)]
#[serde(default)]
pub struct Snapshot {
    #[serde(rename = "UpdatedAt", deserialize_with = "time")]
    pub updated_at: Time,
    #[serde(rename = "TickAt", deserialize_with = "time")]
    pub tick_at: Time,
    #[serde(rename = "Runs", deserialize_with = "list")]
    pub runs: Vec<Run>,
    #[serde(rename = "History", deserialize_with = "list")]
    pub history: Vec<Run>,
    #[serde(rename = "Stores", deserialize_with = "list")]
    pub stores: Vec<Store>,
}

fn list<'de, D: Deserializer<'de>, T: Deserialize<'de>>(d: D) -> Result<Vec<T>, D::Error> {
    Ok(Option::<Vec<T>>::deserialize(d)?.unwrap_or_default())
}

impl Default for Snapshot {
    fn default() -> Self {
        Snapshot {
            updated_at: never(),
            tick_at: never(),
            runs: Vec::new(),
            history: Vec::new(),
            stores: Vec::new(),
        }
    }
}

const MAX_SNAPSHOT_BYTES: usize = 4 << 20;
const MAX_SNAPSHOT_RUNS: usize = 1000;

/// A saved snapshot, with the limits of `lambe tui --snapshot`. Returns the
/// snapshot and whether to treat its daemon as running.
pub fn parse_saved(data: &[u8]) -> Result<(Snapshot, bool), String> {
    if data.len() > MAX_SNAPSHOT_BYTES {
        return Err("snapshot is larger than 4 MiB".into());
    }
    #[derive(Deserialize)]
    struct Alive {
        #[serde(rename = "Alive")]
        alive: Option<bool>,
        #[serde(rename = "Runs")]
        runs: Option<serde_json::Value>,
        #[serde(rename = "History")]
        history: Option<serde_json::Value>,
    }
    let decode = |e: serde_json::Error| format!("decode snapshot: {e}");
    let head: Alive = serde_json::from_slice(data).map_err(decode)?;
    if head.runs.is_none() && head.history.is_none() {
        return Err(
            "snapshot must contain Runs or History; use JSON from lambe logs --json".into(),
        );
    }
    let snap: Snapshot = serde_json::from_slice(data).map_err(decode)?;
    if snap.runs.len() + snap.history.len() > MAX_SNAPSHOT_RUNS {
        return Err(format!(
            "snapshot exceeds {MAX_SNAPSHOT_RUNS} runs and history entries"
        ));
    }
    if snap
        .runs
        .iter()
        .chain(&snap.history)
        .any(|r| r.issue_id.trim().is_empty())
    {
        return Err("every run must have an IssueID".into());
    }
    Ok((snap, head.alive.unwrap_or(true)))
}

/// Unicode's format characters (general category Cf), which can reorder or
/// hide text on screen.
fn is_format(c: char) -> bool {
    matches!(c as u32,
        0xAD | 0x600..=0x605 | 0x61C | 0x6DD | 0x70F | 0x890..=0x891 | 0x8E2 | 0x180E
        | 0x200B..=0x200F | 0x202A..=0x202E | 0x2060..=0x2064 | 0x2066..=0x206F | 0xFEFF
        | 0xFFF9..=0xFFFB | 0x110BD | 0x110CD | 0x13430..=0x1343F | 0x1BCA0..=0x1BCA3
        | 0x1D173..=0x1D17A | 0xE0001 | 0xE0020..=0xE007F)
}

fn strip_ansi(s: &str) -> String {
    let mut out = String::with_capacity(s.len());
    let mut chars = s.chars().peekable();
    while let Some(c) = chars.next() {
        if c != '\x1b' {
            out.push(c);
            continue;
        }
        match chars.next() {
            // CSI: parameters, then one final byte.
            Some('[') => {
                for c in chars.by_ref() {
                    if ('\x40'..='\x7e').contains(&c) {
                        break;
                    }
                }
            }
            // OSC, DCS and friends run to BEL or ESC \.
            Some(']' | 'P' | '_' | '^' | 'X') => {
                while let Some(c) = chars.next() {
                    if c == '\x07' || (c == '\x1b' && chars.next_if_eq(&'\\').is_some()) {
                        break;
                    }
                }
            }
            _ => {}
        }
    }
    out
}

/// Outside text with escapes and control characters removed; newlines stay.
pub fn clean(s: &str) -> String {
    strip_ansi(s)
        .chars()
        .filter(|&c| {
            matches!(c, '\n' | '\u{200c}' | '\u{200d}') || !(c.is_control() || is_format(c))
        })
        .collect()
}

/// `clean`, collapsed to one line.
pub fn one_line(s: &str) -> String {
    clean(s).split_whitespace().collect::<Vec<_>>().join(" ")
}

pub const CLOSED_EXTERNALLY: &str = "stopped: closed externally";

pub fn phase_word(phase: &str, stalled: bool) -> String {
    match phase {
        _ if stalled => "stalled",
        "stopped: gate green" => "passed",
        "stopped: gate red" => "failed",
        "stopped: gate escalation" => "escalated",
        CLOSED_EXTERNALLY => "closed",
        p if p.starts_with("stopped") => "stopped",
        "" => "unknown",
        p => return one_line(p),
    }
    .into()
}

pub fn is_active(phase: &str) -> bool {
    matches!(
        phase,
        "running" | "gating" | "preparing" | "claiming" | "queued" | "retry" | "deferred"
    )
}

fn since(now: Time, t: Time) -> Duration {
    (now - t).to_std().unwrap_or_default()
}

/// How long an active run has been silent past the threshold, or zero.
pub fn silent_for(run: &Run, now: Time, stall_after: Duration) -> Duration {
    if !matches!(
        run.phase.as_str(),
        "running" | "gating" | "preparing" | "claiming"
    ) {
        return Duration::ZERO;
    }
    let last = run.last_output_at.max(run.last_activity_at);
    if stall_after.is_zero() || !is_set(last) {
        return Duration::ZERO;
    }
    let age = since(now, last);
    if age > stall_after {
        age
    } else {
        Duration::ZERO
    }
}

/// Whether a human has to act on this run: daemon.NeedsAttention.
pub fn needs_attention(run: &Run, now: Time, stall_after: Duration) -> bool {
    matches!(
        run.phase.as_str(),
        "retry" | "deferred" | "interrupted" | "stopped: gate escalation" | "stopped: gate red"
    ) || !silent_for(run, now, stall_after).is_zero()
}

/// `8s`, `4m`, `3h` or `2d`.
pub fn age(d: Duration) -> String {
    let s = d.as_secs();
    match s {
        0..60 => format!("{s}s"),
        60..3600 => format!("{}m", s / 60),
        3600..172_800 => format!("{}h", s / 3600),
        _ => format!("{}d", s / 86400),
    }
}

/// Whole minutes, at least one: `4m`, `1h5m`.
pub fn short_age(d: Duration) -> String {
    let m = ((d.as_secs() + 30) / 60).max(1);
    match (m / 60, m % 60) {
        (0, m) => format!("{m}m"),
        (h, m) => format!("{h}h{m}m"),
    }
}

pub fn countdown(now: Time, wake: Time) -> String {
    let d = since(wake, now);
    if d < Duration::from_secs(1) {
        "due".into()
    } else {
        format!("in {}", age(d))
    }
}

pub fn elapsed(now: Time, t: Time) -> Duration {
    since(now, t)
}

/// One group per issue, newest group first, headline attempt first:
/// daemon.GroupHistory.
pub fn group_history(entries: Vec<Run>) -> Vec<Vec<Run>> {
    let weak = |p: &str| p.is_empty() || p == "interrupted";
    let mut at: HashMap<String, usize> = HashMap::new();
    let mut groups: Vec<Vec<Run>> = Vec::new();
    for run in entries {
        let i = *at.entry(run.issue_id.clone()).or_insert_with(|| {
            groups.push(Vec::new());
            groups.len() - 1
        });
        groups[i].push(run);
    }
    for group in &mut groups {
        group.sort_by(|a, b| {
            b.attempt
                .cmp(&a.attempt)
                .then(weak(&a.phase).cmp(&weak(&b.phase)))
                .then(b.updated_at.cmp(&a.updated_at))
        });
        group.dedup_by_key(|r| r.attempt);
    }
    groups.sort_by_key(|g| std::cmp::Reverse(g[0].updated_at));
    groups
}
