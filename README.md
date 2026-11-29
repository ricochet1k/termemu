# termemu

[![Go Reference](https://pkg.go.dev/badge/github.com/ricochet1k/termemu.svg)](https://pkg.go.dev/github.com/ricochet1k/termemu)
[![CI](https://github.com/ricochet1k/termemu/actions/workflows/ci.yml/badge.svg)](https://github.com/ricochet1k/termemu/actions/workflows/ci.yml)
[![Go 1.23+](https://img.shields.io/badge/go-1.23%2B-00ADD8.svg)](go.mod)
[![License: MIT](https://img.shields.io/badge/license-MIT-blue.svg)](LICENSE)

**Terminal emulation for Go.** Run a program in a PTY, parse everything it
writes, and get the screen back as data — text, colors, cursor, hyperlinks,
scrollback. Render it, snapshot it, serialize it, or hand a live session to
another process.

```go
backend := &termemu.PTYBackend{}
cmd := exec.Command("git", "log", "--color=always")
backend.Attach(cmd)
cmd.Start()

term := termemu.New(&termemu.EmptyFrontend{}, backend)
_ = cmd.Wait()

termemu.PrintTerminal(term) // the screen, already parsed
```

## About

termemu is the emulation layer of a terminal and nothing above it. It doesn't
own a window, draw glyphs, or read a config file: it parses bytes, holds
state, and emits a `Frontend` callback stream when you want to paint the
result somewhere.

Its behavior is compared against tmux in an opt-in differential test rather
than asserted from memory. Where termemu and tmux disagree, that's a bug with
a name.

## Features

- **Real emulation.** Scroll margins, deferred wrap, alternate screens, tabs,
  insert/delete, origin and insert modes, DEC Special Graphics. Grapheme
  clusters are one cell, not N cells.
- **Both directions of input.** Mouse reporting in four encodings (X10,
  UTF-8, SGR, urxvt) plus SGR-pixels, and the Kitty keyboard protocol parsed
  and encoded.
- **The screen is data.** `Snapshot`/`Restore` deep-copies the emulator state,
  and every public value type round-trips through JSON and gob, so a snapshot
  is a save file.
- **Scrollback with reflow.** Logical lines rebuilt at the current width,
  scroll IDs that stay stable across eviction, and an append hook so you never
  poll.
- **Live sessions move.** `Pause` a terminal, pass the pty file descriptors to
  another process, and the same running `vim` continues there.
- **Any renderer.** One `Frontend` interface with region-level damage under a
  lock you can't misuse, plus a batched ANSI renderer (`TTYFrontend`) in the
  box.

## What termemu is not

- Not a terminal **application**. No window, no config format, no GPU
  renderer. `TTYFrontend` is there for demos and simple CLIs.
- Not a **pty library**. It wraps `creack/pty` and adds the screen; if all you
  need is a pipe to a child process, use that directly.
- Not a **multiplexer**. Panes, tabs, and sessions are policy above this
  layer — termemu gives you the screen, the scrollback, and the handoff to
  build them on.

## Install

Requires Go 1.23 or newer.

```bash
go get github.com/ricochet1k/termemu
```

## Quickstart

### Render a command in your own terminal

`NewTTYFrontend` writes ANSI to an `io.Writer` and wires itself to the
terminal, so the screen appears where you are. The full interactive example —
raw mode, `SIGWINCH`, input forwarding — is in
[`examples/tty`](examples/tty).

```go
tty := termemu.NewTTYFrontend(os.Stdout)
backend := &termemu.PTYBackend{}
cmd := exec.Command("sh", "-c", "ls --color=always")
backend.Attach(cmd)
cmd.Start()

term := termemu.NewWithMode(tty, backend, termemu.TextReadModeRune)
tty.Attach(termemu.Region{X: 0, Y: 0, X2: 80, Y2: 24})
_ = cmd.Wait()
tty.Detach()
```

### React to output instead of drawing it

Implement `Frontend` and get called with the terminal lock held and a
`LockedView`, so you can read any state atomically:

```go
type watcher struct{ termemu.EmptyFrontend }

func (watcher) RegionChanged(v termemu.LockedView, r termemu.Region, _ termemu.ChangeReason) {
    w, h := v.Size()
    fmt.Printf("damage %v-%v in %dx%d\n", r, h, w, h)
}
```

See [`examples/simple`](examples/simple) for a complete program.

## Coverage

| Area | |
| --- | --- |
| Cursor movement, wrapping, scroll margins, insert/delete, tabs | ✅ |
| SGR modes, 16/256/RGB color, underline color, palette and default colors | ✅ |
| Main and alternate screens (`?47`, `?1047`, `?1048`, `?1049`) | ✅ |
| Unicode: grapheme clusters, wide CJK, emoji ZWJ sequences, combining marks | ✅ |
| Mouse reporting (X10, UTF-8, SGR, SGR-pixels, urxvt) | ✅ |
| Kitty keyboard protocol, cursor key modes, modifier encoding | ✅ |
| OSC 8 links, 52 clipboard, 6/7 cwd, 9/777 notifications, 133 prompt marks | ✅ |
| OSC 7577 program-resume reports (verify + callback; records/execution are the host's) | ✅ |
| Synchronized output, `DECRQM`, `DECREQTPARM`, `DECSCUSR`, resize and title | ✅ |
| Snapshots, JSON/gob serialization, process handoff | ✅ |
| Sixel, kitty graphics protocol, inline images | ➖ not planned |

This table is maintained by hand; update it when you add or drop a feature
family.

## Documentation

- [Semantics and details](docs/semantics.md) — scrollback, lifecycle, handoff,
  snapshots, serialization, modern features
- [API reference](https://pkg.go.dev/github.com/ricochet1k/termemu)
- [Examples](examples) — `simple`, `tty`, `unicode_test`, `esctest` (escape
  debugger), `tmux` (differential harness)
- [Keyboard protocol notes](docs/keyboard-protocol.rst)

## Testing

```bash
go test ./...
go test -race ./...
```

`scripts/bench.sh` runs the benchmarks (with `PROFILE=1` for CPU and heap
profiles). The opt-in differential test against tmux is described in
[semantics.md](docs/semantics.md#differential-testing-against-tmux);
`scripts/run_tmux_diff.sh` runs it.

## License

MIT. See [LICENSE](LICENSE).
