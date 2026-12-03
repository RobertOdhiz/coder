# coder

[![CI](https://github.com/RobertOdhiz/coder/actions/workflows/ci.yml/badge.svg)](https://github.com/RobertOdhiz/coder/actions/workflows/ci.yml)
[![License](https://img.shields.io/badge/license-Apache--2.0-blue.svg)](LICENSE)
[![Go](https://img.shields.io/badge/go-1.26%2B-00ADD8.svg)](go.mod)

A coding assistant for the terminal that supports local models through [Ollama](https://ollama.com) and optional hosted providers. Local inference requires no API key.

coder is built to get reliable work out of small models (7B–14B parameters) on an ordinary laptop. Instead of trusting what the model says it did, it checks: real syntax checks after every edit, the project's own tests before a task is accepted, and a reviewer that reads the actual diffs.

![coder fixing a bug and adding a test](docs/images/overview.png)

## Contents

- [Install](#install)
- [Quick start](#quick-start)
- [Using coder](#using-coder)
- [Hosted models](#hosted-models)
- [How it works](#how-it-works)
- [Safety](#safety)
- [Security](#security)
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

The installers download the release for your platform, verify its signature and checksum (see [Security](#security)), and put `coder` in `~/.local/bin` (or `%LOCALAPPDATA%\Programs\coder` on Windows). Nothing is installed if verification fails. Later, `coder -update` installs new releases with the same checks.

For local inference, install [Ollama](https://ollama.com/download) and pull a code model:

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

Every step is one row. Click a row (or `tab` into the transcript, `↑↓`, `enter`) to expand it: the full command and its complete output, the whole diff of an edit, what a search found, and the reasoning behind the step. Click again to collapse it. `ctrl+t` shows the reasoning for every step, `ctrl+o` expands every row, and `ctrl+d` opens the full diff of a file: all of this session's changes to it against the original. Press `F2` to select and copy text with your terminal. Press it again to restore mouse scrolling and click-to-expand. Answers render Markdown headings, bold text, and fenced code. Expanded file reads show source syntax colours.

![Thinking and details shown](docs/images/details.png)

![Diff view](docs/images/diff.png)

### Pointing at files and running commands

Type `@` to point at a file; `tab` completes the path. The file's contents go straight to the agents, which is the most reliable way to get accurate results in a large project. Type `/` for commands.

![File and command completion](docs/images/menus.png)

### Questions and decisions

coder answers in the way the request needs:

- **General questions** ("what is a goroutine?") are answered directly, without tools.
- **Questions about the project** ("how is the discount applied?") are answered from the code, read-only, quoting the relevant lines and where they are.
- **Changes** ("fix…", "can you add…?") get the full set of agents and checks.

If you say not to change anything ("don't change any files", "read-only", "just explain"), coder enforces it: editing tools are removed and commands need your approval.

When a change needs a decision only you can make, coder asks with options: its recommendation first, a reason for each, single or multiple choice, and a row to type your own answer. You review the answer before it is sent. Coder asks when the task and code leave a choice that materially changes the result. It handles routine decisions using existing project conventions and asks at most three times per task.

### The final report

Every change ends with a short report: what was done, what could not be done, what coder was unsure about, and any follow-up that remains. A **Checked** line, written by coder rather than the model, lists the tests that actually ran and passed and whether the reviewer approved, so "the tests pass" is never just a claim.

### Long commands run in the background

A command still running after 30 seconds (or when you press `ctrl+g`) continues in the background. Its output goes to `.coder/jobs/…log` and a short progress file next to it is rewritten every 30 seconds. The agent carries on with work that does not depend on it and waits for the result only when it needs it; you can keep typing other requests meanwhile. Running jobs appear in the side panel, and `/jobs` lists them.

### Running commands yourself

Start a message with `!` to run a command in your own terminal, for example `!git status` or `!sudo apt install sqlite3`. The input turns amber to show it is a command. It runs outside the sandbox with your permissions, and prompts such as sudo's password work. Afterwards coder shows it in the transcript and gives its output to the coder with your next message.

When the coder needs something only you can do (admin rights, a login, network access the sandbox blocks), it suggests a command with the reason. You can run it, edit it first, or skip it. If you run it, the output goes straight back to the coder.

### Scrolling and history

The whole conversation stays on screen: scroll back with the mouse wheel or trackpad, `pgup`/`pgdn`, or `home`/`end`. A bar shows when you are scrolled up and how far below the latest output is. When you open coder again in a project, your recent questions and answers from earlier sessions are shown, so it reads as one continuous chat.

### Approvals

Edits are applied straight away (and can be undone). Deleting files and running commands that are not on the allow list ask first:

![Approval prompt](docs/images/approval.png)

### Keys

| Key | Action |
| --- | --- |
| `enter` | Send. While a task runs, the message is queued and runs next |
| `alt+enter` | New line |
| `!command` | Run a command yourself; coder sees its output |
| `@` / `/` | Complete a file path / a command |
| `esc` | Stop the running task |
| `f2` | Toggle terminal text selection |
| `ctrl+t` | Show or hide thinking |
| `ctrl+o` | Show or hide details |
| `ctrl+d` | Diff of the selected or last changed file |
| `ctrl+z` | Undo the last change |
| `ctrl+g` | Move a running command to the background |
| click / `tab` `enter` | Expand or collapse a step |
| `tab` | Move to the changed files panel (`↑↓` select, `enter` diff) |
| `ctrl+b` | Show or hide the side panel |
| `?` | All shortcuts |
| `ctrl+c` twice | Quit |

### Commands

| Command | Action |
| --- | --- |
| `/clear` (or `/new`) | Clear the chat and start fresh. Otherwise follow-ups such as "now add a docstring" know about the previous task |
| `/undo`, `/diff` | Undo or show the last change |
| `/model` | Switch model |
| `/jobs` | Background jobs and their progress files |
| `/memory` | Show notes kept from earlier tasks |
| `/config` | Where the config file is |
| `/quit` | Quit |

### Flags

```
coder [flags] [folder]            open folder (default: current directory)
coder -p "task" [flags] [folder]  run one task without the interface and exit

-model NAME   use this model (saved to the project config)
-yes          approve all edits, deletes and commands for this run
-models       list installed models
-update       update to the latest release (signature-verified)
-version      print the version
```

### Scripts and CI

`coder -p "task"` runs a single task without the interface. Progress goes to stderr, the final summary to stdout, and the exit code is non-zero if the task failed. Anything that would need approval is refused unless you pass `-yes`.

```sh
coder -p "fix the failing test" ~/src/myapp
```

## Hosted models

coder runs local Ollama models by default. It can also use hosted models from these providers:

| Provider | Add with | Example model |
| --- | --- | --- |
| Anthropic (Claude) | `coder add anthropic` | `anthropic/claude-opus-5-5` |
| Google Gemini | `coder add gemini` | `gemini/gemini-2.5-pro` |
| OpenAI | `coder add openai` | `openai/gpt-5` |
| Ollama Cloud | `coder add ollama-cloud` | `ollama-cloud/gemma4:31b` |
| Groq | `coder add groq` | `groq/llama-3.3-70b-versatile` |

`coder add` asks for an API key (the input is hidden), checks the connection, and saves it in your user config folder (`providers.json`, readable only by you). The provider's models then show up in `/model`, marked *hosted*. You can also pick one directly:

```sh
coder add ollama-cloud
coder -models
coder -model ollama-cloud/gemma4:31b
```

Ollama Cloud connects directly using an [Ollama API key](https://docs.ollama.com/cloud/api) and works without a local Ollama server. Setup sends a short test prompt to verify the key. Select an ID from `coder -models` if the example is unavailable.

- **Keys from the environment** work without `coder add`: `ANTHROPIC_API_KEY`, `GEMINI_API_KEY` (or `GOOGLE_API_KEY`), `OPENAI_API_KEY`, `GROQ_API_KEY`, `OLLAMA_API_KEY`. For Claude, pressing enter instead of pasting a key uses your `ant auth login` credentials.
- `coder providers` lists what is connected, with masked keys. `coder remove groq` forgets a provider and its key.
- **Privacy:** with a hosted model, your prompts and the project files coder reads are sent to that provider. Local models never leave your machine.
- **When a provider is unavailable** (rate limited, out of quota, down, or rejecting its key), coder first retries transient errors. If it still can't get through, it asks what to do: wait and try again, switch to a model from another provider you connected, or use a local Ollama model if you have one. A switch lasts for the session; your saved model is not changed. With `coder -p`, the recommended choice is taken automatically.
- Hosted models get a 32k context window by default (`num_ctx` in the config overrides it). They do not use your computer's memory, and Ollama does not need to be running.
- Claude requests go through the official Anthropic SDK and Gemini through its native API. Groq and OpenAI use the OpenAI-compatible API. On Claude Fable 5.2/5.1, Opus 5.5/5 and Sonnet 5.5, a request Claude declines is passed to a fallback model automatically instead of failing the step.

More providers will be added one at a time, after each is tested.

## How it works

coder splits a task between agents that share one loaded model, so it never needs more memory than a single model:

| Agent | Role |
| --- | --- |
| **explorer** | Finds and reads the relevant code (read-only) and writes a short brief. Small projects skip it and the coder sees every file directly. |
| **coder** | Plans the task as a checklist, edits files and runs commands. |
| **tester** | Not a model. Syntax-checks each file the moment it changes, runs the project's build and tests before a task is accepted, checks that new tests actually ran, and checks project hygiene (no hard-coded secrets, no stray files, no docs nobody asked for). |
| **reviewer** | Checks the result against the actual diffs, files and test output, not against the coder's own summary. |
| **checker** | Guards reading and answering. Before a read or list runs, it catches paths that don't exist (and offers the closest real ones) and repeated reads (with a summary of the file and what hasn't been read yet). After a question is answered, it checks that cited files and lines exist and that the answer is backed by the code that was read; if not, the coder gets two more lookups to fix it. |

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
- Commands run in a sandbox. They have no network access and cannot write outside the project, tool caches and temp folders; `.git` and `.coder` are read-only to them (macOS: `sandbox-exec`; Linux: `bubblewrap` if installed). On top of that, on every platform including Windows, coder snapshots the project's source and config files before a command and restores anything the command changed, deleted or created, so a test or build script cannot alter your code. Package installs you approve run outside the sandbox because they need the network.
- Every step is written to a journal before it runs. If coder is closed or crashes in the middle of a task, it offers to resume next time.
- Before each task coder reads free memory and sizes the model's context and CPU threads so it runs alongside your other apps. Only local model is loaded at a time, and Ollama unloads it when idle.

## Security

### Signed releases

Every release's `checksums.txt` lists the SHA-256 of each archive and of both installers, and is signed with the coder release key (ECDSA P-256). The public key is pinned in `install.sh`, `install.ps1` and the `coder` binary, so:

- the installers refuse to install if the signature does not verify, the checksums or archive were altered, or the signature is missing;
- `coder -update` applies the same checks before replacing itself, atomically;
- a mirror (`CODER_DOWNLOAD_URL`) is safe to use, because what it serves is verified against the pinned key.

The installers also only use HTTPS (TLS 1.2 or newer, including redirects), reject malformed versions and URLs, extract nothing but the `coder` binary, never use `sudo`, and run only after the whole script has downloaded. Each release also carries GitHub build provenance attestations, which tie the files to the workflow run that built them. The private key exists only as a GitHub Actions secret, and the release workflow refuses to publish if it is missing or does not match the pinned public key. Workflow actions are pinned to commit hashes.

Release key fingerprint (SHA-256 of the DER public key):

```
33d38ca434a28066c50e20a8f5f2bf6c7d0846ec5ecda33eb721045e867a2e07
```

### Verifying a release by hand

```sh
curl -fsSLO https://github.com/RobertOdhiz/coder/releases/latest/download/checksums.txt
curl -fsSLO https://github.com/RobertOdhiz/coder/releases/latest/download/checksums.txt.sig
curl -fsSL https://raw.githubusercontent.com/RobertOdhiz/coder/main/internal/update/signing.pub -o coder.pub
openssl dgst -sha256 -verify coder.pub -signature checksums.txt.sig checksums.txt   # must print "Verified OK"
sha256sum --check --ignore-missing checksums.txt                                    # after downloading an archive
gh attestation verify coder_linux_amd64.tar.gz --repo RobertOdhiz/coder            # optional: build provenance
```

To audit the installer before running it, download `install.sh` from a release, check it against the signed `checksums.txt` as above, read it, then run it.

### Reporting a vulnerability

Please report security problems privately through GitHub's [security advisories](https://github.com/RobertOdhiz/coder/security/advisories/new) rather than in a public issue.

## Configuration

`.coder/config.toml` in each project:

```toml
model = "qwen2.5-coder:7b"
# explorer_model = "qwen2.5-coder:7b"          # override automatic research model
# review_model = "groq/openai/gpt-oss-120b"   # override automatic answer checker and diff reviewer
keep_alive = "5m"       # how long Ollama keeps the model loaded when idle
max_steps = 40          # tool steps per task
num_ctx = 0             # context size; 0 picks one from free memory
no_review = false       # skip the reviewer and answer checker (faster, less reliable)
no_sandbox = false      # run commands without the sandbox and source guard
sandbox_network = false # let sandboxed commands use the network
allowed_commands = ["go", "npm", "python3", "pytest"]  # run without asking

[approve]
edits = true            # apply edits without asking
deletes = false
commands = false
```

Use IDs from `coder -models` for the optional roles. The explorer gives the main model relevant paths and evidence. The review model checks answers against source and changes against their diffs and test output. The main model handles edits and incorporates feedback. When a role is unset, coder looks for a separate chat model on the local Ollama server that fits available memory. If the main model is hosted and a local candidate is unavailable, coder can use a smaller listed variant from the same model family or the same provider’s listed default. Otherwise the main model handles the role. Use `"main"` for either role to keep it on the main model. Coder only uses a second hosted provider for a specialist when you explicitly configure it. A hosted specialist receives the source or diff it needs for that role. Project questions skip the explorer, and exploration for changes has a 20-second limit.

Other files in `.coder/`: `memory.md` keeps short notes on past tasks for later sessions, `index.json` is the symbol index, `sessions/` holds the journals of the last 10 sessions, and `jobs/` the output and progress of recent commands. All but the config are git-ignored.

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
| `internal/providers` | Hosted model discovery, authentication, and routing |
| `internal/agent` | Agent roles, the tool loop, edit repairs and guards |
| `internal/verify` | Syntax checks, build and test detection, hygiene checks, Go import fixes |
| `internal/index` | The symbol index |
| `internal/sandbox` | Sandboxed commands, the source guard and background jobs |
| `internal/workspace` | Sandboxed, atomic file operations |
| `internal/journal` | Crash recovery and undo |
| `internal/sysinfo` | Memory detection and context sizing |
| `internal/tui` | The interface |
| `cmd/coder-eval` | The accuracy benchmark |

Releases are built and signed by GoReleaser when a `v*` tag is pushed. Before the first release, create the signing key with `scripts/rotate-signing-key.sh` (it stores the private key as the `CODER_SIGNING_KEY` secret and pins the public key in the installers and `internal/update`; commit the result). The same script rotates the key. `scripts/test-installers.sh` and `scripts/test-installers.ps1` test the installers against signed, tampered and forged releases; CI runs them on every push.

## License

Copyright 2026 Robert Odhiambo. Licensed under the [Apache License, Version 2.0](LICENSE); see also [NOTICE](NOTICE).
