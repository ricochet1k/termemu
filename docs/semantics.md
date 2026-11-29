# termemu semantics

Detailed behavior for the parts of termemu that have rules worth writing down.
For the pitch and a quickstart, see the [README](../README.md).

## Scrollback

Capacity is set at construction with `WithScrollback(rows)`; the default is
`DefaultScrollbackRows`.

```go
sb := term.Scrollback()
base, next := sb.Range()
for id := base; id < next; id++ {
    row, ok := sb.Row(id)
    if ok {
        fmt.Println(row.PlainTextString())
    }
}

// Reflown at current terminal width:
logical := sb.LogicalLine(termemu.ScrollID(3))
for _, row := range logical {
    fmt.Println(row.PlainTextString())
}

// Row counts and clearing (CSI 3 J also clears; screen untouched):
fmt.Println(sb.Len())
sb.Clear()

// Scrollback has its own snapshot/restore, separate from Terminal.Snapshot:
snap := sb.Snapshot()
if err := sb.Restore(snap); err != nil {
    // errors.Is(err, termemu.ErrScrollbackSnapshotInvalid)
}
```

Only scrolls starting at the top of the screen enter scrollback;
scrolling inside a mid-screen scroll region (CSI r margins) never does.
Returned rows own copies of their spans, so mutating them is safe.
ScrollIDs are monotonic across `Clear` (no ID is ever reused). Do not call
`Terminal.Scrollback` methods from inside a `Frontend` callback (deadlock:
callbacks already hold the terminal lock). Inside a callback use
`v.Scrollback()`, which returns the no-lock `LockedScrollback`
(`Range`, `Row`, `LogicalLine`, `MovePos`, `Len`). From a callback, use
`v.Snapshot()` and `v.Scrollback().Snapshot()` for deep copies;
`Terminal.Snapshot` and `*Scrollback.Snapshot` lock and would deadlock
there.

To avoid polling, implement the optional `termemu.ScrollbackListener`
extension on your frontend. It is called once per capture batch, with the
terminal lock held, and receives the newly appended `[first, next)` IDs:

```go
type myFrontend struct{ *termemu.EmptyFrontend }

func (f *myFrontend) ScrollbackRowsAppended(v termemu.LockedView, first, next termemu.ScrollID) {
    sb := v.Scrollback() // callback already holds the lock
    for id := first; id < next; id++ {
        if row, ok := sb.Row(id); ok {
            fmt.Println(row.PlainTextString())
        }
    }
}
```

Alternate-screen output never produces rows and `Clear()` does not call the
listener. Do not retain the view beyond the callback.

## Lifecycle

Backends, read loops, and locks. Terminals own a background read-loop goroutine. Shut them down explicitly:

```go
term := termemu.NewWithMode(&termemu.EmptyFrontend{}, backend, termemu.TextReadModeRune)
// ... run commands ...
_ = term.Close()  // idempotent; unblocks Read so the loop exits promptly
<-term.Done()     // closed when the read loop exits
if err := term.Err(); err != nil {
    // non-nil: the loop died on a backend error (io.EOF is clean, Err() == nil)
}
```

`Close`, `Done`, and `Err` do not take the terminal state lock, so they can be
called from a `Frontend` callback (which already holds it) without deadlocking.

`PTYBackend.Close()` (also called by `Terminal.Close()`) closes the pty pair;
later `Read`/`Write`/`Attach` fail with `io.ErrClosedPipe` instead of
reopening it. `Resize(w, h)` emits one full-screen `RegionChanged` with the
`CRResize` reason so frontends know to repaint at the new size. Shrinking the
height on the main screen pushes the lost top rows into scrollback and shifts
the surviving content up; resizing the alt screen only resizes it.

`PTYBackend.Attach()` injects `TERM=xterm-256color` and `COLORTERM=truecolor`
into the child environment by default. Truecolor is advertised via
`COLORTERM` because DA1 has no truecolor parameter. Set `PTYBackend.AutoEnv`
to override the list, or to an empty non-nil slice to disable injection:

```go
backend := &termemu.PTYBackend{AutoEnv: []string{"TERM=screen-256color"}}
backend := &termemu.PTYBackend{AutoEnv: []string{}} // inject nothing
```

Injected entries replace same-key values already present in `cmd.Env`;
other environment variables are left alone.

### Locking

Plain read methods (`Size`, `CursorPos`, `Line`, `ANSILine`, `StyledLine`,
`StyledLines`, `GetViewFlag/Int/String`) take the terminal lock
themselves, so they are safe from any goroutine. For atomic multi-reads use
`term.View(func(v termemu.LockedView) { ... })`. Every `Frontend` callback
also receives a `LockedView` as its first argument; read state through it
(including `v.Scrollback()`) instead of the locking methods, which would
deadlock from a callback.

```go
term.View(func(v termemu.LockedView) {
    w, h := v.Size()
    line := v.Line(0)
    _, _ = w, h, line
})
```

## Pause and process handoff

`Terminal.Pause(ctx)` parks the read loop and returns a `Handoff` containing
screen and scrollback snapshots, the terminal size, and the reader/parser
state (bytes already read but not applied, plus any partial escape command).
It also carries the OSC 7577 resume token and the per-pid last-accepted report
time, so a handed-off terminal keeps accepting the running programs' reports.
`Terminal.Resume()` continues a same-process paused loop.

To move a terminal to another process, the old process pauses, sends the
backend file descriptors, then closes/exits. The new process adopts the fds
and creates a terminal with `NewFromHandoff`, which restores everything before
starting the read loop:

```go
// Old process: pause, then send h and the fds (SCM_RIGHTS, cmd.ExtraFiles,
// or your IPC of choice).
h, err := term.Pause(ctx)
master, slave := backend.Master(), backend.Slave() // owned by backend
// ... transfer master/slave and h ...
_ = term.Close() // now safe to close/exit; Resume is no longer needed

// New process: wrap received fds and adopt them, then rebuild.
backend := &termemu.PTYBackend{}
if err := backend.Adopt(os.NewFile(masterFD, "ptmx"), os.NewFile(slaveFD, "pts")); err != nil {
    // handle
}
term, err := termemu.NewFromHandoff(frontend, backend, h)
```

`PTYBackend.Master()` and `Slave()` return the owned files (`Slave()` may be
nil after `AdoptMaster`). The sender may close its copies after transferring
them, because the descriptor is duplicated into the receiving process.
`NewFromHandoff` validates the backend and size; if the receiving terminal has
a different size, set `h.Size` to the target size before calling it. The
snapshot content is resized into that size. On a restore error it closes the
backend. Use `AdoptMaster` when only the master is available (no
`Attach`/reuse after that).

Pause interrupts a blocked read by setting a deadline through the optional
`SetReadDeadline` method (`PTYBackend`, `NoPTYBackend` when its reader supports
deadlines such as `*os.File`, and `TeeBackend`). A backend may instead provide
`Wake` to interrupt the read. If neither is available (or the deadline setter
returns `errors.ErrUnsupported` and there is no `Wake`), `Pause` returns
`ErrPauseUnsupported` immediately rather than blocking until the next byte.

```go
h, err := term.Pause(ctx) // leaves the loop paused
if err != nil { /* cancelled or loop already stopped */ }
if err := term.Resume(); err != nil { /* ... */ }
```

## PTY reuse and adoption

### Reusable PTY (multiple commands)

```go
backend := &termemu.PTYBackend{}

cmd1 := exec.Command("sh", "-c", "echo first")
backend.Attach(cmd1)
cmd1.Start()
cmd1.Wait()

// Same PTY, same terminal state:
cmd2 := exec.Command("sh", "-c", "echo second")
backend.Attach(cmd2)
cmd2.Start()
```

### Adopting an existing pty

If something else already opened the pty pair, hand it to the backend with
`Adopt` (or `AdoptMaster`). The backend takes ownership of the files it is
given: `Close` (also via `Terminal.Close`) closes them. Call `Adopt` before
constructing the Terminal or opening the backend.

```go
master, slave := existingFiles() // both are *os.File
backend := &termemu.PTYBackend{}
if err := backend.Adopt(master, slave); err != nil {
    // nil master, closed/already-open backend, or already has a pty
}
term := termemu.New(&termemu.EmptyFrontend{}, backend)

// Raw file descriptors can be wrapped as files first:
slave := os.NewFile(uintptr(fd), "pts")
_ = backend.Adopt(master, slave)
// Master only (no Attach; Read surfaces EOF/EIO instead of reuse):
_ = backend.AdoptMaster(master)
```

With `slave == nil` (from `AdoptMaster`), `Open` and `Attach` return an error
because there is no slave to attach a command to. `Read` then does a plain
master read and surfaces EOF/EIO so the read loop can exit; it does not wait
for reuse. `Write`, `SetSize`, `Close`, `PID`, and `Wait` behave as usual
(`PID` is 0 and `Wait` errors since no command was attached).

## Snapshots

`Snapshot()` deep-copies both screen buffers plus cursor, style, margins,
auto-wrap, wrapped flags, view flags/ints/strings, keyboard modes, and the
active OSC 8 link. The scrollback buffer and backend/process state are not
included. `Restore()` accepts snapshots of any size: it resizes the screens
(and the backend) to the snapshot dimensions, truncating or padding lines, and
emits a full-screen `RegionChanged` with `CRRestore` so frontends repaint.

From a `Frontend` callback or inside `Terminal.View`, use `v.Snapshot()` and
`v.Scrollback().Snapshot()` instead: they are the no-lock variants of
`Terminal.Snapshot()` and `Scrollback.Snapshot()`. `Restore` has no view
variant (the view is read-only).

```go
snap := term.Snapshot()
// ... run more output or otherwise mutate the screen ...
if err := term.Restore(snap); err != nil {
    // errors.Is(err, termemu.ErrSnapshotSizeMismatch) for an invalid snapshot
}
```

Restoring does not touch the scrollback buffer, and a snapshot stays
independent of the terminal after it is taken. Use `Scrollback.Snapshot()`
and `Scrollback.Restore()` separately when scrollback history must be saved;
they preserve row IDs and keep the ring's `Base`/`Next` monotonic.

New screens start with auto-wrap (DECAWM, `CSI ? 7`) enabled, matching xterm.

## Serialization

All public value types (`Style`, `Span`, `Line`, `Region`, `Pos`, `Row`,
`ScrollbackSnapshot`, `ScreenState`, and `Snapshot`) round-trip through both
`encoding/json` and `encoding/gob`. `Style` and the keyboard-mode state inside
`Snapshot` use custom JSON/gob encoders; `Style`'s JSON shape is
`{"fg":<uint32>,"bg":<uint32>,"underlineColor":<uint32>}`, where the numbers
are the packed internal representation (not palette indexes), not `{}`.

## Modern terminal features

- **Synchronized output:** `DECSET/DECRST 2026` sets/clears the
  `VFSynchronizedOutput` view flag. The core performs no batching itself;
  frontends may defer repaints while the flag is set.
- **Hyperlinks:** `OSC 8 ; params ; URI` starts a link, an empty URI ends
  it. Spans written while a link is active carry it in `Span.Link`
  (preserved through wrapping, scrollback, and line slicing; blank/erased
  spans never carry a link). The TTY frontend does not re-emit OSC 8.
- **Clipboard:** if the frontend implements
  `ClipboardSink` (`Clipboard(v LockedView, selection string, data []byte)`), OSC 52
  payloads are base64-decoded and forwarded with the requested selection.
  Queries (`data == "?"`) are never answered or forwarded, and malformed
  base64 is ignored. Called with the terminal lock held and a `LockedView`:
  read through the view, do not call locking terminal methods from
  `Clipboard`.
- **Working directory:** `OSC 7` (and legacy `OSC 6`) set
  `VSCurrentDirectory`. `OSC 7` no longer sets `VSCurrentFile`; no OSC
  sequence sets it.
- **Palette:** the terminal owns a 256-entry RGB palette (`OSC 4`) and default
  fg/bg/cursor colors (`OSC 10`/`11`/`12`), reset by `104`/`110`-`112` and by
  RIS. Cells keep palette indexes; frontends resolve them with
  `LockedView.PaletteColor` / `DefaultForeground` / `DefaultBackground` /
  `CursorColor`. Palette state is part of `Snapshot`.
- **Shell integration:** `OSC 133` marks go to the optional
  `ShellIntegration`; `OSC 9`/`777` notifications go to `NotificationSink`.
- **Program resume:** `OSC 7577` reports are strictly parsed, the `mac` is
  checked against the backend's `OSC7577_TOKEN`, and the `time` window and
  per-pid ordering rules are enforced. Verified reports reach an optional
  `ProgramResumeSink` (`ProgramResume(v LockedView, ProgramResumeReport)`),
  including rejected reports so the host can drop that owner's records.
  Reports with a bad `mac` or `time` are ignored and never reach the sink.
  termemu does not store, persist, or execute resume records: those are the
  host application's trust decisions. `PTYBackend.Attach` injects the token
  into every child as `OSC7577_TOKEN`, and `Handoff` carries it across a
  process handoff. `NoPTYBackend` mints a token but cannot inject it.

## Differential testing against tmux

The opt-in `TestDifferentialTmux` starts a private tmux server (it does not
need to run inside tmux), renders a sequence in tmux, renders the same sequence
through termemu, feeds termemu's screen back through tmux for canonical
capture, and compares the screen and cursor. It needs `tmux` installed:

```bash
scripts/run_tmux_diff.sh
# or
TERMEMU_TMUX_DIFF=1 go test -run '^TestDifferentialTmux' -v .
```

The curated corpus compares styled screens and cursor positions; a seeded
random corpus compares visible text and cursor positions. The harness normalizes
both paths through tmux, including tab expansion and blank-line attributes.
Scrollback comparison is covered by `TestDifferentialTmuxScrollback`, which
captures history rows with `-S -N` and compares them against the scrollback
ring plus the visible screen.
