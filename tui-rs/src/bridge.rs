// SPDX-License-Identifier: GPL-3.0-or-later

//! The Go engine, reached through `lambe tui --bridge`: JSON lines both ways.
//! Nothing here reads lambe's state or task stores itself.

use std::io::{BufRead, BufReader, Write};
use std::process::{Child, ChildStdin, Command, Stdio};
use std::sync::mpsc::{Receiver, channel};
use std::thread;

use serde::{Deserialize, Serialize};

use crate::data::Snapshot;

#[derive(Deserialize, Default, Clone)]
#[serde(default)]
pub struct Workflow {
    pub name: String,
    pub preview: String,
}

#[derive(Deserialize, Default)]
#[serde(default)]
pub struct Hello {
    pub bridge: u32,
    pub stall_after_ms: u64,
    pub tracker_path: String,
    pub workflows: Vec<Workflow>,
    pub queue: bool,
    pub readiness: bool,
    pub rename: bool,
    #[serde(rename = "move")]
    pub can_move: bool,
    pub remove_label: String,
}

#[derive(Deserialize, Default, Clone)]
#[serde(default)]
pub struct Blocker {
    pub id: String,
    pub title: String,
}

#[derive(Deserialize, Default, Clone)]
#[serde(default)]
pub struct ReadyRow {
    pub id: String,
    pub title: String,
    pub reason: String,
    pub blocked: bool,
    pub blockers: Vec<Blocker>,
}

#[derive(Deserialize, Default)]
#[serde(default)]
pub struct Reply {
    pub id: u64,
    pub error: String,
    pub missing: bool,
    pub unchanged: bool,
    pub alive: bool,
    pub snapshot: Option<Snapshot>,
    pub rows: Option<Vec<ReadyRow>>,
    pub task: String,
}

#[derive(Serialize, Default)]
pub struct Request<'a> {
    pub id: u64,
    pub op: &'a str,
    pub task: &'a str,
    pub title: &'a str,
    pub workflow: &'a str,
    pub force: bool,
}

pub struct Bridge {
    child: Child,
    stdin: Option<ChildStdin>,
    pub replies: Receiver<Reply>,
    pub hello: Hello,
    next: u64,
}

impl Bridge {
    /// Starts `engine tui --bridge` with the same `--config` and `--store`.
    pub fn start(engine: &str, args: &[String]) -> Result<Self, String> {
        let mut child = Command::new(engine)
            .args(["tui", "--bridge"])
            .args(args)
            .stdin(Stdio::piped())
            .stdout(Stdio::piped())
            .stderr(Stdio::piped())
            .spawn()
            .map_err(|e| format!("start {engine}: {e}"))?;
        let stdin = child.stdin.take();
        let mut lines = BufReader::new(child.stdout.take().ok_or("no engine stdout")?).lines();
        let hello: Option<Hello> = lines
            .next()
            .and_then(Result::ok)
            .and_then(|l| serde_json::from_str(&l).ok());
        let Some(hello) = hello.filter(|h| h.bridge == 1) else {
            let out = child.wait_with_output().map_err(|e| e.to_string())?;
            let why = String::from_utf8_lossy(&out.stderr);
            return Err(format!(
                "{engine} did not start a bridge: {}",
                why.lines().next().unwrap_or("no output")
            ));
        };
        // The engine's later stderr must not fill a pipe nobody reads.
        if let Some(mut stderr) = child.stderr.take() {
            thread::spawn(move || std::io::copy(&mut stderr, &mut std::io::sink()));
        }
        let (send, replies) = channel();
        thread::spawn(move || {
            for line in lines.map_while(Result::ok) {
                let reply = serde_json::from_str(&line).unwrap_or_else(|e| Reply {
                    error: format!("engine reply: {e}"),
                    ..Reply::default()
                });
                if send.send(reply).is_err() {
                    return;
                }
            }
        });
        Ok(Bridge {
            child,
            stdin,
            replies,
            hello,
            next: 0,
        })
    }

    /// Sends a request and returns its id.
    pub fn send(&mut self, mut request: Request) -> Result<u64, String> {
        self.next += 1;
        request.id = self.next;
        let mut line = serde_json::to_string(&request).map_err(|e| e.to_string())?;
        line.push('\n');
        self.stdin
            .as_mut()
            .ok_or("engine closed")?
            .write_all(line.as_bytes())
            .map_err(|e| format!("engine: {e}"))?;
        Ok(self.next)
    }
}

impl Drop for Bridge {
    /// Closing stdin ends the engine after it finishes writes in flight.
    fn drop(&mut self) {
        self.stdin.take();
        let _ = self.child.wait();
    }
}
