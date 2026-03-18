# qmands

`qmands` is a Go TUI that treats your terminal like a chatbox and queues commands while one is running.

<img width="2470" height="732" alt="image" src="https://github.com/user-attachments/assets/94e8cccd-835d-4105-9b2d-011b2f687fc5" />


## Features

- FIFO command queue
- Streaming output pane per job
- Two execution modes:
  - `shared`: one persistent shell session (stateful `cd`, `export`, aliases)
  - `isolated`: each command runs in a fresh shell
- Cancel, retry, and remove queued jobs
- Persistent history at `~/.config/qmands/state.json`

## Run

```bash
go run ./cmd/qmands
```

## Keys

- `Enter`: queue command
- `Tab`: toggle mode for next command
- `Up/Down`: select job
- `PgUp` / `PgDn`: scroll queue page
- `Ctrl+Up` / `Ctrl+Down`: scroll output line
- `Home` / `End`: jump output top/bottom
- `Mouse wheel`: scroll output
- `Ctrl+D`: delete selected pending job
- `Ctrl+R`: retry selected completed/failed/canceled job
- `Ctrl+C`: cancel running job (or quit if idle)
- `Ctrl+Q`: quit
