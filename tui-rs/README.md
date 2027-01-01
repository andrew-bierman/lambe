# lambe-tui-dev

A trial [ratatui](https://ratatui.rs) front end for the lambe dashboard, built on
the shared [`tui-kit`](https://github.com/andrew-bierman/pawl/tree/feat/ratatui-tui/crates/tui-kit).
It is not installed or released, and `lambe tui` is unchanged.

```sh
go build -o .dev/lambe-engine-dev ./cmd/lambe
cargo build --release --manifest-path tui-rs/Cargo.toml   # Rust 1.96.1
tui-rs/target/release/lambe-tui-dev --engine "$PWD/.dev/lambe-engine-dev" [--config FILE] [--store NAME]
tui-rs/target/release/lambe-tui-dev --snapshot examples/demo/snapshot.json   # needs no engine
```

The engine stays in Go. `lambe tui --bridge` serves the snapshot and the task
actions `lambe tui` itself uses, as JSON lines over stdin and stdout, so the
Rust side reads no lambe state or task store.

## Layout

A status bar, then the queue grouped by what each run needs (needs you, working,
waiting, finished) beside the selected run's live output. From 120 columns the
two sit side by side, with outcomes per hour under the list when there is room.
Narrower terminals stack them, and `enter` gives the output the whole screen.
The bar in each working row, and the gauge above the output, show how much of
the stall allowance a quiet agent has used.

The wheel scrolls whatever is under the pointer and a click selects a run or a
tab. Shift+drag still selects text in most terminals.

Colours are the terminal's own. It is asked for its background so the quiet
shades suit light and dark themes; `LAMBE_THEME=dark|light|ansi` overrides that,
and `NO_COLOR` is honoured.

`tui-kit` supplies only plumbing here: key names, the list cursor, text fitting
and test snapshots. The layout and the event loop (which needs the mouse) are
local.
