# coder

[![CI](https://github.com/RobertOdhiz/coder/actions/workflows/ci.yml/badge.svg)](https://github.com/RobertOdhiz/coder/actions/workflows/ci.yml)
[![License](https://img.shields.io/badge/license-Apache--2.0-blue.svg)](LICENSE)
[![Go](https://img.shields.io/badge/go-1.26%2B-00ADD8.svg)](go.mod)

A coding assistant for the terminal that runs entirely on your machine, using local models through [Ollama](https://ollama.com). No API keys, and your code never leaves your computer.

coder is built to get reliable work out of small models (7B–14B parameters) on an ordinary laptop. Instead of trusting what the model says it did, it checks: real syntax checks after every edit, the project's own tests before a task is accepted, and a reviewer that reads the actual diffs.

![coder fixing a bug and adding a test](docs/images/overview.png)

## Contents

- [Install](#install)
- [Quick start](#quick-start)
- [Using coder](#using-coder)
- [How it works](#how-it-works)
- [Safety](#safety)
- [Configuration](#configuration)
- [Accuracy](#accuracy)
- [Development](#development)
- [License](#license)

## Install

**Linux and macOS**

```sh
curl -fsSL https://raw.githubusercontent.com/RobertOdhiz/coder/main/install.sh | sh
```

**Windows** (PowerShell)

```powershell
irm https://raw.githubusercontent.com/RobertOdhiz/coder/main/install.ps1 | iex
```

**From source** (Go 1.26+)

```sh
go install github.com/RobertOdhiz/coder/cmd/coder@latest
```

The installers download the release for your platform, verify its SHA-256 checksum, and put `coder` in `~/.local/bin` (or `%LOCALAPPDATA%\Programs\coder` on Windows).

coder also needs [Ollama](https://ollama.com/download) and at least one model. A code model works best:

```sh
ollama pull qwen2.5-coder:7b
```

## Quick start

```sh
cd ~/src/myapp
coder
```

The first time you open a folder, coder asks for permission to work in it and lets you pick a model. The choice is saved in `.coder/config.toml`.

![Folder access and model picker](docs/images/setup.png)

Then describe what you want:

```
the total in cart.py ignores quantity, fix it and add a test
```

## Using coder

### Reading the screen

| Area | What it shows |
| --- | --- |
| Header | The project, the model and context size, and a badge with what coder is doing right now |
| Transcript | One aligned row per step: which agent, what it did, and the result (`+3 −1`, `ok`, `exit 1`, `approved`) |
| Side panel | The task plan with progress, and every changed file with its net `+/−` |
| Activity line | A spinner and the current state, with the model's reasoning as it is generated |
| Input box | Where you type; its border takes the colour of the current state |
| Shortcut bar | The keys that matter right now |

The badge, spinner and input border share one colour per state, so you can tell at a glance what is happening:

| State | Meaning |
| --- | --- |
| **Ready** / **Typing** | Waiting for you |
| **Exploring** | The explorer is finding the relevant code |
| **Thinking** | The coder is deciding its next step |
| **Writing** | The coder is producing an edit |
| **Running** / **Testing** | A command or the project's tests are running |
| **Reviewing** | The reviewer is checking the result |
| **Needs you** | An approval or a question is waiting |
| **Done** / **Failed** / **Stopped** | The task ended |

### Seeing how it thinks, and what changed

`ctrl+t` shows the reasoning behind every step. `ctrl+o` shows details: command output, and for edits just the lines that changed. `ctrl+d` opens the full diff of a file: all of this session's changes to it against the original.

![Thinking and details shown](docs/images/details.png)

![Diff view](docs/images/diff.png)

### Pointing at files and running commands

Type `@` to point at a file; `tab` completes the path. The file's contents go straight to the agents, which is the most reliable way to get accurate results in a large project. Type `/` for commands.

![File and command completion](docs/images/menus.png)

### Approvals

Edits are applied straight away (and can be undone). Deleting files and running commands that are not on the allow list ask first:

![Approval prompt](docs/images/approval.png)

### Keys

| Key | Action |
| --- | --- |
| `enter` | Send. While a task runs, the message is queued and runs next |
| `alt+enter` | New line |
| `@` / `/` | Complete a file path / a command |
| `esc` | Stop the running task |
| `ctrl+t` | Show or hide thinking |
| `ctrl+o` | Show or hide details |
| `ctrl+d` | Diff of the selected or last changed file |
| `ctrl+z` | Undo the last change |
| `tab` | Move to the changed files panel (`↑↓` select, `enter` diff) |
| `ctrl+b` | Show or hide the side panel |
| `?` | All shortcuts |
| `ctrl+c` twice | Quit |

### Commands

| Command | Action |
| --- | --- |
| `/new` | Start fresh. Otherwise follow-ups such as "now add a docstring" know about the previous task |
| `/undo`, `/diff` | Undo or show the last change |
| `/model` | Switch model |
| `/memory` | Show notes kept from earlier tasks |
| `/config` | Where the config file is |
| `/clear`, `/quit` | Clear the screen, quit |

### Flags

```
coder [flags] [folder]            open folder (default: current directory)
coder -p "task" [flags] [folder]  run one task without the interface and exit

-model NAME   use this model (saved to the project config)
-yes          approve all edits, deletes and commands for this run
-models       list installed models
-version      print the version
```

### Scripts and CI

`coder -p "task"` runs a single task without the interface. Progress goes to stderr, the final summary to stdout, and the exit code is non-zero if the task failed. Anything that would need approval is refused unless you pass `-yes`.

```sh
coder -p "fix the failing test" ~/src/myapp
```

## How it works

coder splits a task between agents that share one loaded model, so it never needs more memory than a single model:

| Agent | Role |
| --- | --- |
| **explorer** | Finds and reads the relevant code (read-only) and writes a short brief. Small projects skip it and the coder sees every file directly. |
| **coder** | Plans the task as a checklist, edits files and runs commands. |
| **tester** | Not a model. Syntax-checks each file the moment it changes, runs the project's build and tests before a task is accepted, checks that new tests actually ran, and checks project hygiene (no hard-coded secrets, no stray files, no docs nobody asked for). |
| **reviewer** | Checks the result against the actual diffs, files and test output, not against the coder's own summary. |

Small models make predictable mistakes, and coder corrects the ones with a clear answer instead of letting them derail a task:

- Model output is constrained by a JSON schema per tool, so a malformed or incomplete action cannot be generated.
- Edits use line numbers. Common slips are repaired: a range one line off, a range too short for a full rewrite, lost indentation, tabs versus spaces, duplicated neighbouring lines, a new function written over an existing line.
- Go imports and formatting are fixed automatically.
- Loops are detected (repeated calls, repeating sequences, steps without progress) and stopped early.
- A plan step can only be ticked off once something was actually changed or run.

A symbol index (`.coder/index.json`) lets both agents jump straight to a definition by name. It is updated incrementally and after every edit.

## Safety

- File access is limited to the folder you opened. Paths that escape it, including through symlinks, are refused. `.git` and `.coder` are never touched.
- Edits are applied straight away and can be undone with `ctrl+z`. Deletes and shell commands ask first, except build and test tools on the allow list. Installing packages always asks, even for allow-listed tools.
- Every step is written to a journal before it runs. If coder is closed or crashes in the middle of a task, it offers to resume next time.
- Before each task coder reads free memory and sizes the model's context and CPU threads so it runs alongside your other apps. Only one model is ever loaded, and Ollama unloads it when idle.

## Configuration

`.coder/config.toml` in each project:

```toml
model = "qwen2.5-coder:7b"
keep_alive = "5m"       # how long Ollama keeps the model loaded when idle
max_steps = 40          # tool steps per task
num_ctx = 0             # context size; 0 picks one from free memory
no_review = false       # skip the reviewer agent (faster, less reliable)
allowed_commands = ["go", "npm", "python3", "pytest"]  # run without asking

[approve]
edits = true            # apply edits without asking
deletes = false
commands = false
```

Other files in `.coder/`: `memory.md` keeps short notes on past tasks for later sessions, `index.json` is the symbol index, and `sessions/` holds the journals of the last 10 sessions. All but the config are git-ignored.

Environment: `OLLAMA_HOST` if Ollama is not on `127.0.0.1:11434`; `CODER_DEBUG=1` writes raw model replies to `debug.log` in the session folder.

## Accuracy

A benchmark in `cmd/coder-eval` runs coder on small tasks in Python, Go and JavaScript (fix a bug, add a function, rename across files, write tests, validate input) and scores each with a hidden check the model never sees. With `qwen2.5-coder:7b` on a 16 GB laptop, two attempts per task:

| Version | Passed |
| --- | --- |
| Before the tester and edit repairs | 0 of 8 |
| Current | 11 of 16 (69%) |

Results vary by a task or so between runs. The remaining failures are mostly reasoning rather than mechanics, for example input validation that forgets `None`, and edits to existing test files, which 7B models still get wrong. Larger models do better if you have the memory for them.

```sh
go run ./cmd/coder-eval -model qwen2.5-coder:7b -n 2
```

## Development

```sh
go test ./...
go build -o bin/coder ./cmd/coder
```

| Package | Purpose |
| --- | --- |
| `internal/agent` | Agent roles, the tool loop, edit repairs and guards |
| `internal/verify` | Syntax checks, build and test detection, hygiene checks, Go import fixes |
| `internal/index` | The symbol index |
| `internal/workspace` | Sandboxed, atomic file operations |
| `internal/journal` | Crash recovery and undo |
| `internal/sysinfo` | Memory detection and context sizing |
| `internal/tui` | The interface |
| `cmd/coder-eval` | The accuracy benchmark |

Releases are built by GoReleaser when a `v*` tag is pushed.

## License

[Apache License 2.0](LICENSE)
