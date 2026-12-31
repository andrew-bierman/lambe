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
