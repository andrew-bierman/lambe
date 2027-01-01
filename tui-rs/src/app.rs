// SPDX-License-Identifier: GPL-3.0-or-later

//! State and keys. Behaviour follows internal/surface/tui/{model,commands,actions}.go.

use std::collections::{HashMap, HashSet};
use std::io::Write;
use std::path::{Path, PathBuf};
use std::process::Command;
use std::sync::Arc;
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::mpsc::{Receiver, Sender, TryRecvError, channel};
use std::thread;
use std::time::{Duration, Instant};

use base64::Engine;
use chrono::Utc;
use tui_kit::crossterm::event::{KeyCode, KeyEvent, MouseButton, MouseEvent, MouseEventKind};
use tui_kit::keys::name;
use tui_kit::ratatui::layout::{Position, Rect};
use tui_kit::{Cursor, Flow};

use crate::bridge::{Bridge, ReadyRow, Reply, Request};
use crate::data::*;
use crate::filter;
use crate::theme::Theme;

pub const DEFAULT_STALL: Duration = Duration::from_secs(300);
const POLL: Duration = Duration::from_millis(250);
const READINESS_EVERY: Duration = Duration::from_secs(15);
const TOAST_TTL: Duration = Duration::from_secs(4);
const YANK_TIMEOUT: Duration = Duration::from_secs(3);
const MAX_COPY_BYTES: usize = 48 * 1024;
const TITLE_LIMIT: usize = 160;

#[derive(Clone, Copy, PartialEq, Eq, Debug)]
pub enum View {
    Queue,
    Attention,
    History,
}

/// A palette entry's effect.
#[derive(Clone, PartialEq, Debug)]
pub enum Act {
    Show(View),
    Activity,
    Help,
    Move,
    MoveTo(String),
    Remove,
    Rename,
    Inspect,
    Latest,
    CopyId,
    CopyOutput,
    CopyWorkspace,
    OpenFiles,
    OpenEditor,
    Session,
    RunShell,
    StoreShell,
    Queue(String),
}

#[derive(Clone)]
pub struct Entry {
    pub label: String,
    pub desc: String,
    pub hint: &'static str,
    pub act: Act,
}

fn entry(label: impl Into<String>, desc: impl Into<String>, hint: &'static str, act: Act) -> Entry {
    Entry {
        label: label.into(),
        desc: desc.into(),
        hint,
        act,
    }
}

/// A one-line text field.
#[derive(Default)]
pub struct Input {
    pub text: String,
    /// Cursor, in characters.
    pub at: usize,
}

impl Input {
    pub fn with(text: &str) -> Self {
        Input {
            text: text.to_string(),
            at: text.chars().count(),
        }
    }

    fn byte(&self, at: usize) -> usize {
        self.text
            .char_indices()
            .nth(at)
            .map_or(self.text.len(), |(i, _)| i)
    }

    fn key(&mut self, key: &KeyEvent, limit: usize) {
        let len = self.text.chars().count();
        match name(key).as_str() {
            "left" => self.at = self.at.saturating_sub(1),
            "right" => self.at = (self.at + 1).min(len),
            "home" | "ctrl+a" => self.at = 0,
            "end" | "ctrl+e" => self.at = len,
            "backspace" if self.at > 0 => {
                self.at -= 1;
                self.text.remove(self.byte(self.at));
            }
            "ctrl+u" => {
                self.text.replace_range(..self.byte(self.at), "");
                self.at = 0;
            }
            "ctrl+w" => {
                let head = &self.text[..self.byte(self.at)];
                let keep = head.trim_end().rfind(' ').map_or(0, |i| i + 1);
                let end = head.len();
                self.at = head[..keep].chars().count();
                self.text.replace_range(keep..end, "");
            }
            key_name => {
                let c = match key.code {
                    KeyCode::Char(c) if !key_name.starts_with("ctrl+") => c,
                    KeyCode::Delete if self.at < len => {
                        self.text.remove(self.byte(self.at));
                        return;
                    }
                    _ => return,
                };
                if len < limit && !c.is_control() {
                    self.text.insert(self.byte(self.at), c);
                    self.at += 1;
                }
            }
        }
    }
}

#[derive(Clone, PartialEq)]
pub enum Form {
    Queue(String),
    Rename(String),
    Confirm(String),
}

pub enum Mode {
    Browse,
    Filtering,
    Help {
        scroll: usize,
    },
    Activity,
    Palette {
        entries: Vec<Entry>,
        query: Input,
        selected: usize,
    },
    Form {
        form: Form,
        input: Input,
    },
}

pub struct Toast {
    pub text: String,
    pub error: bool,
    /// `None` stays until replaced: an operation in flight.
    pub until: Option<Instant>,
}

/// A program that takes over the terminal.
pub struct External {
    pub program: String,
    pub args: Vec<String>,
    pub dir: PathBuf,
}

enum Pending {
    Snapshot,
    Readiness,
    Queue,
    Rename(String, String),
    /// The message to show when it succeeds.
    Change(String),
}

enum Done {
    Toast(String, bool),
    Session(String, Result<String, String>),
}

/// Where the last frame put the things a mouse can point at.
#[derive(Default)]
pub struct Hits {
    pub tabs: Vec<(View, Rect)>,
    pub list: Rect,
    /// Screen row and the visible index drawn there.
    pub rows: Vec<(u16, usize)>,
    pub log: Rect,
}

pub struct App {
    pub snapshot: Snapshot,
    pub alive: bool,
    pub error: Option<String>,
    pub missing: bool,
    pub loading: bool,
    pub saved: bool,
    pub stall_after: Duration,
    pub host: String,
    pub bridge: Option<Bridge>,
    pub upcoming: Vec<Run>,
    unsafe_ids: HashSet<String>,
    pub readiness_error: bool,

    pub view: View,
    /// The rows of the current view, before filtering.
    pub items: Vec<Run>,
    /// Indices into `items` that pass the filter, best first.
    pub visible: Vec<usize>,
    /// Attempts of each issue, for the history view.
    pub groups: HashMap<String, Vec<Run>>,
    pub cursor: Cursor,
    selected: Option<(String, i64, Time)>,
    pub query: Input,
    pub focus_detail: bool,
    /// Detail body rows scrolled off the top, unless following the end.
    pub scroll: usize,
    pub follow: bool,
    /// Body rows and the largest scroll, as last drawn.
    pub page: usize,
    pub max_scroll: usize,

    pub mode: Mode,
    pub toast: Option<Toast>,
    yank: Option<Instant>,
    pub session: Option<(String, String)>,

    pending: HashMap<u64, Pending>,
    queue_pending: bool,
    polled: Option<Instant>,
    readiness_at: Option<Instant>,
    done: (Sender<Done>, Receiver<Done>),
    pub external: Option<External>,
    pub quit: Arc<AtomicBool>,
    pub frame: usize,
    pub theme: Theme,
    pub hits: Hits,
    /// First list row on screen.
    pub list_offset: usize,
}

impl App {
    pub fn new(bridge: Option<Bridge>) -> Self {
        let stall_after = bridge
            .as_ref()
            .map(|b| b.hello.stall_after_ms)
            .filter(|&ms| ms > 0)
            .map_or(DEFAULT_STALL, Duration::from_millis);
        App {
            snapshot: Snapshot::default(),
            alive: false,
            error: None,
            missing: false,
            loading: true,
            saved: false,
            stall_after,
            host: "localhost".into(),
            bridge,
            upcoming: Vec::new(),
            unsafe_ids: HashSet::new(),
            readiness_error: false,
            view: View::Queue,
            items: Vec::new(),
            visible: Vec::new(),
            groups: HashMap::new(),
            cursor: Cursor::default(),
            selected: None,
            query: Input::default(),
            focus_detail: false,
            scroll: 0,
            follow: true,
            page: 1,
            max_scroll: 0,
            mode: Mode::Browse,
            toast: None,
            yank: None,
            session: None,
            pending: HashMap::new(),
            queue_pending: false,
            polled: None,
            readiness_at: None,
            done: channel(),
            external: None,
            quit: Arc::default(),
            frame: 0,
            theme: Theme::default(),
            hits: Hits::default(),
            list_offset: 0,
        }
    }

    /// A read-only view of a saved snapshot.
    pub fn saved(snapshot: Snapshot, alive: bool) -> Self {
        let mut app = App::new(None);
        app.saved = true;
        app.apply(snapshot, alive);
        app
    }

    pub fn now(&self) -> Time {
        Utc::now()
    }

    /// Takes in a new snapshot.
    pub fn apply(&mut self, snapshot: Snapshot, alive: bool) {
        (self.error, self.missing, self.loading) = (None, false, false);
        self.snapshot = snapshot;
        self.alive = alive;
        self.rebuild();
    }

    pub fn apply_readiness(&mut self, rows: Vec<ReadyRow>) {
        self.unsafe_ids.clear();
        self.upcoming = rows
            .into_iter()
            .map(|row| {
                let id = clean(&row.id).replace(['\u{200c}', '\u{200d}'], "");
                if id != row.id {
                    self.unsafe_ids.insert(id.clone());
                }
                let mut reason = row.reason;
                if row.blocked && !row.blockers.is_empty() {
                    let list: Vec<_> = row
                        .blockers
                        .iter()
                        .map(|b| format!("{} · {}", b.id, b.title))
                        .collect();
                    reason += &format!("\n\nBlocked by\n{}", list.join("\n"));
                }
                Run {
                    issue_id: id,
                    title: one_line(&row.title),
                    phase: if row.blocked { "blocked" } else { "ready" }.into(),
                    tail: reason,
                    ..Run::default()
                }
            })
            .collect();
    }

    pub fn runs_for(&self, view: View) -> Vec<Run> {
        if view == View::History {
            return self.history().into_iter().map(|g| g[0].clone()).collect();
        }
        let now = self.now();
        // A stopped daemon's rows are history, never stalled.
        let stall = if self.alive {
            self.stall_after
        } else {
            Duration::ZERO
        };
        let attention = view == View::Attention;
        let mut runs: Vec<Run> = self
            .snapshot
            .runs
            .iter()
            .filter(|r| !attention || needs_attention(r, now, stall))
            .cloned()
            .collect();
        let seen: HashSet<&str> = self
            .snapshot
            .runs
            .iter()
            .map(|r| r.issue_id.as_str())
            .collect();
        runs.extend(
            self.upcoming
                .iter()
                .filter(|r| !seen.contains(r.issue_id.as_str()))
                .filter(|r| !attention || r.phase == "blocked")
                .cloned(),
        );
        runs
    }

    fn history(&self) -> Vec<Vec<Run>> {
        let mut entries = self.snapshot.history.clone();
        entries.extend(
            self.snapshot
                .runs
                .iter()
                .filter(|r| !self.alive || r.phase.starts_with("stopped:"))
                .cloned(),
        );
        group_history(entries)
    }

    /// Recomputes the rows, keeping the same issue selected.
    pub fn rebuild(&mut self) {
        self.groups = if self.view == View::History {
            self.history()
                .into_iter()
                .map(|g| (g[0].issue_id.clone(), g))
                .collect()
        } else {
            HashMap::new()
        };
        self.items = self.runs_for(self.view);
        self.refilter();
    }

    fn refilter(&mut self) {
        let terms = filter::parse(&self.query.text);
        let now = self.now();
        let mut hits: Vec<(usize, usize, usize)> = self
            .items
            .iter()
            .enumerate()
            .filter_map(|(i, run)| {
                let score = filter::score(&terms, &self.fields(run, now))?;
                let section = if self.view == View::Queue {
                    self.section(run, now)
                } else {
                    0
                };
                Some((section, score, i))
            })
            .collect();
        hits.sort_by_key(|&(section, score, _)| (section, score));
        self.visible = hits.into_iter().map(|h| h.2).collect();
        let found = self.selected.as_ref().and_then(|(id, attempt, at)| {
            self.visible.iter().position(|&i| {
                let r = &self.items[i];
                r.issue_id == *id
                    && (self.view != View::History
                        || (r.attempt == *attempt && r.updated_at == *at))
            })
        });
        match found {
            Some(at) => self.cursor.at = at,
            None => self.cursor.clamp(self.visible.len()),
        }
        self.sync_selection();
    }

    /// Which queue section a run belongs to: needs you, working, waiting or
    /// finished. "Needs you" is exactly what the attention view lists.
    pub fn section(&self, run: &Run, now: Time) -> usize {
        let stall = if self.alive {
            self.stall_after
        } else {
            Duration::ZERO
        };
        if run.phase == "blocked" || needs_attention(run, now, stall) {
            0
        } else if run.phase.starts_with("stopped") {
            3
        } else if matches!(
            run.phase.as_str(),
            "running" | "gating" | "preparing" | "claiming"
        ) {
            1
        } else {
            2
        }
    }

    /// The searchable text of a row: the words the list shows.
    pub fn fields(&self, run: &Run, now: Time) -> [String; 6] {
        let stalled = self.alive && !silent_for(run, now, self.stall_after).is_zero();
        let mut word = phase_word(&run.phase, stalled);
        if !stalled && !self.alive && is_active(&run.phase) {
            word = format!("({word})");
        }
        let store = run.issue_id.split_once('/').map_or("", |(s, _)| s);
        [
            run.issue_id.clone(),
            one_line(&run.title),
            word,
            run.workflow.clone(),
            run.host.clone(),
            store.to_string(),
        ]
    }

    pub fn current(&self) -> Option<&Run> {
        self.items.get(*self.visible.get(self.cursor.at)?)
    }

    /// Records the selected issue; a new one resets the detail pane.
    fn sync_selection(&mut self) {
        let next = self
            .current()
            .map(|r| (r.issue_id.clone(), r.attempt, r.updated_at));
        let moved = match (&self.selected, &next) {
            (Some(a), Some(b)) => a.0 != b.0 || (self.view == View::History && a != b),
            (a, b) => a.is_some() != b.is_some(),
        };
        self.selected = next;
        if moved && self.view != View::Queue {
            (self.scroll, self.follow) = (0, false);
        }
    }

    pub fn set_view(&mut self, view: View) {
        if self.view == view {
            return;
        }
        self.view = view;
        self.focus_detail = false;
        self.cursor = Cursor::default();
        self.list_offset = 0;
        self.selected = None;
        self.rebuild();
        (self.scroll, self.follow) = (0, view == View::Queue);
    }

    /// Several task stores: IDs are `store/issue` and no task action is offered.
    pub fn combined(&self) -> bool {
        !self.snapshot.stores.is_empty()
    }

    pub fn can_queue(&self) -> bool {
        !self.queue_pending
            && self
                .bridge
                .as_ref()
                .is_some_and(|b| b.hello.queue || !b.hello.workflows.is_empty())
    }

    pub fn show_toast(&mut self, text: impl AsRef<str>, error: bool) {
        self.toast = Some(Toast {
            text: one_line(text.as_ref()),
            error,
            until: Some(Instant::now() + TOAST_TTL),
        });
    }

    fn pending_toast(&mut self, text: &str) {
        self.toast = Some(Toast {
            text: text.into(),
            error: false,
            until: None,
        });
    }

    // ---- palette ----

    fn queue_entries(&self) -> Vec<Entry> {
        let Some(bridge) = self.bridge.as_ref().filter(|_| self.can_queue()) else {
            return Vec::new();
        };
        let desc = "add a task for the daemon to run";
        if bridge.hello.workflows.is_empty() {
            return vec![entry(
                "Queue an agent task",
                desc,
                "",
                Act::Queue(String::new()),
            )];
        }
        bridge
            .hello
            .workflows
            .iter()
            .map(|w| {
                entry(
                    format!("Queue task · {}", w.name),
                    w.preview.clone(),
                    "",
                    Act::Queue(w.name.clone()),
                )
            })
            .collect()
    }

    /// The command table for the current selection.
    pub fn commands(&self) -> Vec<Entry> {
        let mut out = vec![
            entry(
                "Show run queue",
                "all runs in flight",
                "1",
                Act::Show(View::Queue),
            ),
            entry(
                "Show runs needing attention",
                "retries, deferred, interrupted, failed gates",
                "2",
                Act::Show(View::Attention),
            ),
            entry(
                "Show attempt history",
                "finished attempts",
                "3",
                Act::Show(View::History),
            ),
            entry(
                "Show activity chart",
                "breakdown of runs and outcomes",
                "",
                Act::Activity,
            ),
            entry("Show key help", "every key for this view", "?", Act::Help),
        ];
        let hello = self.bridge.as_ref().map(|b| &b.hello);
        if let Some(run) = self.current() {
            let editable = !self.saved
                && self.view != View::History
                && !self.unsafe_ids.contains(&run.issue_id)
                && matches!(run.phase.as_str(), "ready" | "queued");
            if let Some(h) = hello.filter(|_| editable) {
                if h.can_move && h.workflows.len() > 1 {
                    out.push(entry(
                        "Move selected task",
                        "change its workflow before dispatch",
                        "",
                        Act::Move,
                    ));
                }
                if !h.remove_label.is_empty() {
                    out.push(entry(
                        format!("{} selected task", h.remove_label),
                        "requires exact task ID confirmation",
                        "",
                        Act::Remove,
                    ));
                }
                if h.rename {
                    out.push(entry(
                        "Rename selected task",
                        "update its title before an agent claims it",
                        "",
                        Act::Rename,
                    ));
                }
            }
            out.push(entry(
                "Inspect selected run",
                "focus the detail pane",
                "enter",
                Act::Inspect,
            ));
            out.push(entry(
                "Jump to latest output",
                "scroll details to the bottom",
                "G",
                Act::Latest,
            ));
            if !self.saved {
                out.push(entry(
                    "Copy issue ID",
                    "to the clipboard (OSC 52)",
                    "yy",
                    Act::CopyId,
                ));
                out.push(entry(
                    "Copy last output",
                    "the selected run's output tail",
                    "yo",
                    Act::CopyOutput,
                ));
            }
            if !run.workspace.is_empty() {
                out.push(entry(
                    "Copy workspace path",
                    "to the clipboard (OSC 52)",
                    "yw",
                    Act::CopyWorkspace,
                ));
                out.push(entry(
                    "Open workspace in file manager",
                    "Finder or xdg-open",
                    "o",
                    Act::OpenFiles,
                ));
                out.push(entry(
                    "Open workspace in $EDITOR",
                    "suspends the dashboard while the editor runs",
                    "O",
                    Act::OpenEditor,
                ));
            }
            if self.bridge.is_some() && !run.thread.is_empty() {
                out.push(entry(
                    "Show agent session details",
                    "provider and workspace of the agent session",
                    "",
                    Act::Session,
                ));
            }
            if self.bridge.is_some() && !run.workspace.is_empty() {
                out.push(entry(
                    "Open run workspace shell",
                    "a shell in the run workspace",
                    "",
                    Act::RunShell,
                ));
            }
        }
        if hello.is_some_and(|h| !h.tracker_path.is_empty()) {
            out.push(entry(
                "Open task-store shell",
                "a shell in the task-store directory",
                "",
                Act::StoreShell,
            ));
        }
        out.extend(self.queue_entries());
        out
    }

    /// The palette entries that match `query`: fuzzy on labels, then descriptions.
    pub fn matches<'a>(entries: &'a [Entry], query: &str) -> Vec<&'a Entry> {
        let query = query.trim();
        if query.is_empty() {
            return entries.iter().collect();
        }
        let mut hits: Vec<(usize, usize)> = entries
            .iter()
            .enumerate()
            .filter_map(|(i, e)| filter::fuzzy(query, &e.label).map(|s| (s, i)))
            .collect();
        hits.sort();
        let by_label: HashSet<usize> = hits.iter().map(|h| h.1).collect();
        let lower = query.to_lowercase();
        hits.into_iter()
            .map(|h| &entries[h.1])
            .chain(entries.iter().enumerate().filter_map(|(i, e)| {
                (!by_label.contains(&i) && e.desc.to_lowercase().contains(&lower)).then_some(e)
            }))
            .collect()
    }

    fn open_palette(&mut self, entries: Vec<Entry>) {
        self.mode = Mode::Palette {
            entries,
            query: Input::default(),
            selected: 0,
        };
    }

    fn new_task(&mut self) {
        let entries = self.queue_entries();
        match entries.len() {
            0 => self.show_toast("Task creation is unavailable in this view", true),
            1 => self.act(entries[0].act.clone()),
            _ => self.open_palette(entries),
        }
    }

    fn form(&mut self, form: Form, text: &str) {
        self.mode = Mode::Form {
            form,
            input: Input::with(text),
        };
    }

    pub fn act(&mut self, act: Act) {
        self.mode = Mode::Browse;
        let run = self.current().cloned();
        let id = run.as_ref().map(|r| r.issue_id.clone()).unwrap_or_default();
        match act {
            Act::Show(view) => {
                self.set_view(view);
                self.focus_detail = false;
            }
            Act::Activity => self.mode = Mode::Activity,
            Act::Help => self.mode = Mode::Help { scroll: 0 },
            Act::Move => {
                let entries = self.bridge.as_ref().map_or_else(Vec::new, |b| {
                    b.hello
                        .workflows
                        .iter()
                        .map(|w| {
                            entry(
                                format!("Move to {}", w.name),
                                w.preview.clone(),
                                "",
                                Act::MoveTo(w.name.clone()),
                            )
                        })
                        .collect()
                });
                self.open_palette(entries);
            }
            Act::MoveTo(workflow) => {
                let ok = format!("Moved {id} to {workflow}");
                self.request("move", &id, "", &workflow, Pending::Change(ok));
            }
            Act::Remove => self.form(Form::Confirm(id), ""),
            Act::Rename => {
                let title = run.map(|r| r.title).unwrap_or_default();
                self.form(Form::Rename(id), &title);
            }
            Act::Inspect => self.focus_detail = true,
            Act::Latest => (self.focus_detail, self.follow) = (true, true),
            Act::CopyId => self.copy(&id.clone(), &id),
            Act::CopyOutput => {
                let tail = clean(&run.map(|r| r.tail).unwrap_or_default());
                self.copy(&format!("output of {id}"), &tail);
            }
            Act::CopyWorkspace => match run.map(|r| r.workspace).filter(|w| !w.is_empty()) {
                Some(path) => self.copy("workspace path", &path),
                None => self.show_toast(format!("{id} has no workspace"), true),
            },
            Act::OpenFiles => self.open_workspace(false),
            Act::OpenEditor => self.open_workspace(true),
            Act::Session => {
                if let Some(run) = run {
                    self.read_session(run.thread);
                }
            }
            Act::RunShell => self.shell(&run.map(|r| r.workspace).unwrap_or_default()),
            Act::StoreShell => {
                let path = self
                    .bridge
                    .as_ref()
                    .map(|b| b.hello.tracker_path.clone())
                    .unwrap_or_default();
                self.shell(&path);
            }
            Act::Queue(workflow) => self.form(Form::Queue(workflow), ""),
        }
    }

    // ---- effects ----

    fn request(&mut self, op: &str, task: &str, title: &str, workflow: &str, pending: Pending) {
        let Some(bridge) = self.bridge.as_mut() else {
            return;
        };
        let force = matches!(pending, Pending::Snapshot) && self.polled.is_none();
        match bridge.send(Request {
            op,
            task,
            title,
            workflow,
            force,
            ..Request::default()
        }) {
            Ok(id) => {
                self.pending.insert(id, pending);
            }
            Err(e) => {
                self.error = Some(e.clone());
                self.show_toast(e, true);
            }
        }
    }

    fn copy(&mut self, what: &str, text: &str) {
        if text.trim().is_empty() {
            return self.show_toast(format!("Nothing to copy: {what} is empty"), true);
        }
        let seq = osc52(text, std::env::var_os("TMUX").is_some());
        let mut out = std::io::stdout().lock();
        match out.write_all(seq.as_bytes()).and_then(|()| out.flush()) {
            Ok(()) => self.show_toast(format!("Copied {what}"), false),
            Err(e) => self.show_toast(format!("copy failed: {e}"), true),
        }
    }

    fn open_workspace(&mut self, editor: bool) {
        let Some(run) = self.current().cloned() else {
            return self.show_toast("No run selected", true);
        };
        let path = run.workspace;
        let problem = if path.is_empty() {
            Some("this run has no workspace".to_string())
        } else if !Path::new(&path).is_absolute() {
            Some(format!("workspace is not an absolute path: {path}"))
        } else if !Path::new(&path).is_dir() {
            Some(format!("workspace is not available: {path}"))
        } else {
            None
        };
        if let Some(problem) = problem {
            return self.show_toast(problem, true);
        }
        if editor {
            let editor = std::env::var("EDITOR").unwrap_or_default();
            let mut words = editor.split_whitespace().map(str::to_string);
            let Some(program) = words.next() else {
                return self.show_toast("set $EDITOR to open a workspace in an editor", true);
            };
            let mut args: Vec<String> = words.collect();
            args.push(path.clone());
            self.external = Some(External {
                program,
                args,
                dir: path.into(),
            });
            return;
        }
        let (send, id) = (self.done.0.clone(), run.issue_id);
        thread::spawn(move || {
            let opener = if cfg!(target_os = "macos") {
                "open"
            } else {
                "xdg-open"
            };
            let done = match Command::new(opener).arg(&path).output() {
                Ok(o) if o.status.success() => Done::Toast(format!("Opened {id} workspace"), false),
                Ok(o) => Done::Toast(format!("open failed: {}", o.status), true),
                Err(e) => Done::Toast(format!("open failed: {e}"), true),
            };
            let _ = send.send(done);
        });
    }

    fn shell(&mut self, path: &str) {
        if !Path::new(path).is_absolute() {
            return self.show_toast(format!("shell requires an absolute path: {path}"), true);
        }
        self.external = Some(External {
            program: std::env::var("SHELL").unwrap_or_else(|_| "/bin/sh".into()),
            args: Vec::new(),
            dir: path.into(),
        });
    }

    fn read_session(&mut self, thread_id: String) {
        let send = self.done.0.clone();
        thread::spawn(move || {
            let result = session_details(&thread_id);
            let _ = send.send(Done::Session(thread_id, result));
        });
    }

    fn submit(&mut self, form: Form, input: Input) {
        let text = input.text.trim().to_string();
        match form {
            Form::Confirm(id) => {
                // Only the exact ID confirms; anything else keeps the prompt open.
                if input.text != id {
                    self.mode = Mode::Form {
                        form: Form::Confirm(id),
                        input,
                    };
                    return;
                }
                let label = self.bridge.as_ref().map(|b| b.hello.remove_label.clone());
                let ok = format!("{} request applied to {id}", label.unwrap_or_default());
                self.request("remove", &id, "", "", Pending::Change(ok));
            }
            _ if text.is_empty() => self.mode = Mode::Form { form, input },
            Form::Rename(id) => {
                let pending = Pending::Rename(id.clone(), text.clone());
                self.request("rename", &id, &text, "", pending);
            }
            Form::Queue(workflow) => {
                self.queue_pending = true;
                self.pending_toast("Queuing…");
                self.request("queue", "", &text, &workflow, Pending::Queue);
            }
        }
    }

    pub fn reply(&mut self, mut reply: Reply) {
        let Some(pending) = self.pending.remove(&reply.id) else {
            if !reply.error.is_empty() {
                self.show_toast(reply.error, true);
            }
            return;
        };
        let failed = !reply.error.is_empty();
        match pending {
            Pending::Snapshot if failed => {
                // Keep the last good snapshot; the banner says it is not current.
                self.loading = false;
                self.missing = reply.missing;
                self.error = (!reply.missing).then_some(reply.error);
            }
            Pending::Snapshot => match reply.snapshot.take() {
                Some(snapshot) => self.apply(snapshot, reply.alive),
                None => {
                    if self.alive != reply.alive {
                        self.alive = reply.alive;
                        self.rebuild();
                    }
                }
            },
            Pending::Readiness => {
                self.readiness_error = failed;
                if !failed {
                    self.apply_readiness(reply.rows.unwrap_or_default());
                    self.rebuild();
                }
            }
            Pending::Queue => {
                self.queue_pending = false;
                if failed {
                    self.show_toast(reply.error, true);
                } else {
                    self.show_toast(format!("Queued {}", reply.task), false);
                }
                self.readiness_at = None;
            }
            Pending::Rename(..) | Pending::Change(_) if failed => {
                self.show_toast(reply.error, true)
            }
            Pending::Rename(id, title) => {
                if let Some(row) = self.upcoming.iter_mut().find(|r| r.issue_id == id) {
                    row.title = one_line(&title);
                }
                self.rebuild();
                self.show_toast(format!("Renamed {id}"), false);
                self.readiness_at = None;
            }
            Pending::Change(ok) => {
                self.show_toast(ok, false);
                self.readiness_at = None;
            }
        }
    }

    // ---- loop ----

    pub fn poll(&mut self) {
        while let Some(next) = self.bridge.as_ref().map(|b| b.replies.try_recv()) {
            match next {
                Ok(reply) => self.reply(reply),
                Err(TryRecvError::Empty) => break,
                Err(TryRecvError::Disconnected) => self.lose_engine(),
            }
        }
        while let Ok(done) = self.done.1.try_recv() {
            match done {
                Done::Toast(text, error) => self.show_toast(text, error),
                Done::Session(thread, result) => {
                    let info = result.unwrap_or_else(|e| format!("Agent session · {e}"));
                    if self.current().is_some_and(|r| r.thread == thread) {
                        self.session = Some((thread, info));
                        (self.focus_detail, self.follow, self.scroll) = (true, false, 0);
                    }
                }
            }
        }
        let Some(readiness) = self.bridge.as_ref().map(|b| b.hello.readiness) else {
            return;
        };
        let waiting = |p: &HashMap<u64, Pending>, snapshot: bool| {
            p.values().any(|v| {
                if snapshot {
                    matches!(v, Pending::Snapshot)
                } else {
                    matches!(v, Pending::Readiness)
                }
            })
        };
        if self.polled.is_none_or(|t| t.elapsed() >= POLL) && !waiting(&self.pending, true) {
            self.request("snapshot", "", "", "", Pending::Snapshot);
            self.polled = Some(Instant::now());
        }
        if readiness
            && self
                .readiness_at
                .is_none_or(|t| t.elapsed() >= READINESS_EVERY)
            && !waiting(&self.pending, false)
        {
            self.request("readiness", "", "", "", Pending::Readiness);
            self.readiness_at = Some(Instant::now());
        }
    }

    /// The engine process is gone: what is on screen can no longer change.
    fn lose_engine(&mut self) {
        self.bridge = None;
        self.pending.clear();
        self.queue_pending = false;
        self.loading = false;
        self.error = Some("the lambe engine process stopped; restart the dashboard".into());
        self.show_toast("the lambe engine process stopped", true);
    }

    pub fn on_tick(&mut self) -> Flow {
        self.frame = self.frame.wrapping_add(1);
        self.poll();
        let now = Instant::now();
        if self.yank.is_some_and(|t| now >= t) {
            self.yank = None;
            self.show_toast("Copy cancelled: no key within 3 s", false);
        }
        if self
            .toast
            .as_ref()
            .is_some_and(|t| t.until.is_some_and(|u| now >= u))
        {
            self.toast = None;
        }
        if self.quit.load(Ordering::Relaxed) || self.external.is_some() {
            Flow::Exit
        } else {
            Flow::Continue
        }
    }

    fn scroll_by(&mut self, delta: isize) {
        let at = if self.follow {
            self.max_scroll
        } else {
            self.scroll.min(self.max_scroll)
        };
        let at = at.saturating_add_signed(delta).min(self.max_scroll);
        self.scroll = at;
        self.follow = at >= self.max_scroll && self.view == View::Queue;
    }

    fn navigate(&mut self, key: &str) {
        let half = (self.page / 2).max(1);
        if self.focus_detail {
            match key {
                "up" | "k" => self.scroll_by(-1),
                "down" | "j" => self.scroll_by(1),
                "pgup" | "K" | "u" | "ctrl+u" => self.scroll_by(-(half as isize)),
                "pgdown" | "J" | "d" | "ctrl+d" => self.scroll_by(half as isize),
                "home" | "g" => (self.scroll, self.follow) = (0, false),
                "end" | "G" => (self.scroll, self.follow) = (self.max_scroll, true),
                _ => {}
            }
            return;
        }
        let len = self.visible.len();
        match key {
            "up" | "k" => self.cursor.up(1),
            "down" | "j" => self.cursor.down(1, len),
            "pgup" | "K" | "u" | "ctrl+u" | "left" => self.cursor.up(half),
            "pgdown" | "J" | "d" | "ctrl+d" | "right" => self.cursor.down(half, len),
            "home" | "g" => self.cursor.at = 0,
            "end" | "G" => self.cursor.at = len.saturating_sub(1),
            _ => return,
        }
        self.sync_selection();
    }

    fn browse(&mut self, key: &str) -> Flow {
        if self.yank.take().is_some() {
            self.toast = None;
            match key {
                "y" | "i" => self.act(Act::CopyId),
                "w" => self.act(Act::CopyWorkspace),
                "o" => self.act(Act::CopyOutput),
                _ => {}
            }
            return Flow::Continue;
        }
        match key {
            "y" if self.current().is_some() => {
                self.yank = Some(Instant::now() + YANK_TIMEOUT);
                self.pending_toast("copy: y id · w workspace · o output · esc cancel");
            }
            "o" => self.open_workspace(false),
            "O" => self.open_workspace(true),
            "q" if self.focus_detail => self.focus_detail = false,
            "q" | "ctrl+c" => return Flow::Exit,
            "tab" => self.focus_detail = !self.focus_detail,
            "enter" if !self.focus_detail && self.current().is_some() => self.focus_detail = true,
            "esc" if self.focus_detail => self.focus_detail = false,
            "esc" if !self.query.text.is_empty() => {
                self.query = Input::default();
                self.refilter();
            }
            ":" | "ctrl+p" => {
                let commands = self.commands();
                self.open_palette(commands);
            }
            "n" if self.can_queue() => self.new_task(),
            "n" if self.combined() && !self.saved => self.show_toast(
                "Several stores: run lambe tui --store NAME to add tasks",
                true,
            ),
            "r" => {
                self.polled = None;
                self.readiness_at = None;
            }
            "1" => self.set_view(View::Queue),
            "2" => self.set_view(View::Attention),
            "3" => self.set_view(View::History),
            "a" => self.set_view(if self.view == View::Attention {
                View::Queue
            } else {
                View::Attention
            }),
            "h" => self.set_view(if self.view == View::History {
                View::Queue
            } else {
                View::History
            }),
            "?" => self.mode = Mode::Help { scroll: 0 },
            "/" => {
                self.focus_detail = false;
                self.mode = Mode::Filtering;
            }
            other => self.navigate(other),
        }
        Flow::Continue
    }

    /// The wheel scrolls what is under the pointer; a click selects a run, a
    /// tab or the output pane.
    pub fn on_mouse(&mut self, mouse: MouseEvent) {
        let step: isize = match mouse.kind {
            MouseEventKind::ScrollUp => -1,
            MouseEventKind::ScrollDown => 1,
            MouseEventKind::Down(MouseButton::Left) => 0,
            _ => return,
        };
        if !matches!(self.mode, Mode::Browse | Mode::Filtering) {
            // Popups take the wheel as arrow keys and ignore clicks.
            if step != 0 {
                let code = if step < 0 { KeyCode::Up } else { KeyCode::Down };
                self.on_key(KeyEvent::from(code));
            }
            return;
        }
        let at = Position::new(mouse.column, mouse.row);
        let over_log = self.hits.log.contains(at);
        if step != 0 {
            if over_log {
                self.scroll_by(step * 3);
            } else if self.hits.list.contains(at) {
                if step < 0 {
                    self.cursor.up(1);
                } else {
                    self.cursor.down(1, self.visible.len());
                }
                self.sync_selection();
            }
            return;
        }
        if let Some(&(view, _)) = self.hits.tabs.iter().find(|(_, r)| r.contains(at)) {
            self.set_view(view);
        } else if over_log {
            self.focus_detail = true;
        } else if self.hits.list.contains(at) {
            self.focus_detail = false;
            if let Some(&(_, row)) = self.hits.rows.iter().find(|(y, _)| *y == mouse.row) {
                self.cursor.at = row;
                self.sync_selection();
            }
        }
    }

    pub fn on_key(&mut self, key: KeyEvent) -> Flow {
        let pressed = name(&key);
        let pressed = pressed.as_str();
        match std::mem::replace(&mut self.mode, Mode::Browse) {
            Mode::Browse => {
                let flow = self.browse(pressed);
                if self.external.is_some() {
                    return Flow::Exit;
                }
                return flow;
            }
            _ if pressed == "ctrl+c" => return Flow::Exit,
            Mode::Filtering => match pressed {
                "esc" => {
                    self.query = Input::default();
                    self.refilter();
                }
                "enter" | "tab" | "shift+tab" => {}
                "up" | "down" | "ctrl+k" | "ctrl+j" => {}
                _ => {
                    self.query.key(&key, TITLE_LIMIT);
                    self.mode = Mode::Filtering;
                    self.refilter();
                }
            },
            Mode::Help { scroll } => match pressed {
                "esc" | "q" | "?" | "enter" => {}
                ":" | "ctrl+p" => {
                    let commands = self.commands();
                    self.open_palette(commands);
                }
                _ => {
                    let scroll = match pressed {
                        "up" | "k" => scroll.saturating_sub(1),
                        "down" | "j" => scroll + 1,
                        "pgup" | "u" => scroll.saturating_sub(self.page / 2),
                        "pgdown" | "d" => scroll + self.page / 2,
                        "home" | "g" => 0,
                        "end" | "G" => usize::MAX / 2,
                        _ => scroll,
                    };
                    self.mode = Mode::Help { scroll };
                }
            },
            Mode::Activity => match pressed {
                "esc" | "enter" | "q" => {}
                ":" | "ctrl+p" => {
                    let commands = self.commands();
                    self.open_palette(commands);
                }
                _ => self.mode = Mode::Activity,
            },
            Mode::Palette {
                entries,
                mut query,
                mut selected,
            } => {
                match pressed {
                    "esc" => return Flow::Continue,
                    "enter" => {
                        let matches = Self::matches(&entries, &query.text);
                        if let Some(e) = matches.get(selected.min(matches.len().saturating_sub(1)))
                        {
                            let act = e.act.clone();
                            self.act(act);
                            return if self.external.is_some() {
                                Flow::Exit
                            } else {
                                Flow::Continue
                            };
                        }
                    }
                    "up" => selected = selected.saturating_sub(1),
                    "down" => {
                        let len = Self::matches(&entries, &query.text).len();
                        selected = (selected + 1).min(len.saturating_sub(1));
                    }
                    _ => {
                        let before = query.text.clone();
                        query.key(&key, TITLE_LIMIT);
                        if before != query.text {
                            selected = 0;
                        }
                    }
                }
                self.mode = Mode::Palette {
                    entries,
                    query,
                    selected,
                };
            }
            Mode::Form { form, mut input } => match pressed {
                "esc" => {}
                "enter" => self.submit(form, input),
                _ => {
                    input.key(&key, TITLE_LIMIT);
                    self.mode = Mode::Form { form, input };
                }
            },
        }
        Flow::Continue
    }
}

/// The clipboard-write sequence; inside tmux it goes through passthrough.
pub fn osc52(text: &str, tmux: bool) -> String {
    let mut from = text.len().saturating_sub(MAX_COPY_BYTES);
    while !text.is_char_boundary(from) {
        from += 1;
    }
    let data = base64::engine::general_purpose::STANDARD.encode(&text[from..]);
    let seq = format!("\x1b]52;c;{data}\x07");
    if tmux {
        format!("\x1bPtmux;{}\x1b\\", seq.replace('\x1b', "\x1b\x1b"))
    } else {
        seq
    }
}

fn session_details(thread: &str) -> Result<String, String> {
    let mut child = Command::new("timeout")
        .args(["5", "showagent", "list", "--json"])
        .stdout(std::process::Stdio::piped())
        .stderr(std::process::Stdio::null())
        .spawn()
        .map_err(|e| format!("could not list Show Agent sessions: {e}"))?;
    let out = child.stdout.take().ok_or("no output")?;
    let parsed: Result<Vec<serde_json::Value>, _> = serde_json::from_reader(out);
    let status = child.wait().map_err(|e| e.to_string())?;
    if !status.success() {
        return Err(format!("could not list Show Agent sessions: {status}"));
    }
    let sessions = parsed.map_err(|e| format!("decode Show Agent session list: {e}"))?;
    let field = |s: &serde_json::Value, name: &str| {
        s.as_object()
            .and_then(|o| o.iter().find(|(k, _)| k.eq_ignore_ascii_case(name)))
            .and_then(|(_, v)| v.as_str())
            .unwrap_or_default()
            .to_string()
    };
    let mut found = sessions.iter().filter(|s| field(s, "id") == thread);
    let session = found
        .next()
        .ok_or("no local Show Agent session matches this run")?;
    if found.next().is_some() {
        return Err("multiple Show Agent sessions match this run".into());
    }
    Ok(clean(&format!(
        "Agent session\nProvider: {}\nUpdated: {}\nWorkspace: {}",
        field(session, "provider"),
        field(session, "updated"),
        field(session, "workspace")
    )))
}
