# The limctl workspace

`limctl serve` is the larger part of limctl: it starts Claude Code and Codex sessions, shows what they change, and lets you approve what they want to run. For limits and running agents alone, see the [README](../README.md).

![A conversation with its file changes](images/conversation.png)

## Set up

```sh
limctl setup
```

`setup` finds `claude` and `codex`, checks that they start, and saves their locations in `~/.config/agent-supervisor/config.json`. It does not touch their settings or logins. If one is somewhere unusual, say so once:

```sh
limctl setup --codex-bin /path/to/codex --codex-home /path/to/codex-home
```

To let Claude Code run commands in isolation, limctl needs [bubblewrap](https://github.com/containers/bubblewrap) (`sudo apt install bubblewrap`, or point to a copy). Programs outside `/usr`, such as a Node.js from nvm, must be named:

```sh
limctl setup --bwrap /path/to/bwrap --toolchain ~/.nvm/versions/node/v26.13.1
```

## Use

```sh
limctl serve
```

This starts the supervisor and prints the address and a one-time sign-in code. From Windows, open the same `localhost` address. `limctl login` prints another code. Ctrl+C stops the agents it started.

To try it without an account or tokens, run `limctl demo`. Words in a prompt pick a scenario: `command`, `patch`, `loop`, `slow`, `ramble`, `hostile`, `crash`.

| Key | |
|:--|:--|
| `Alt+N` | New session |
| `Alt+↑` `Alt+↓` | Previous or next session |
| `/`, `Ctrl+Enter` | Write a message, send it |
| `Alt+F`, `Alt+D` | Files, details |

## What an agent may do

![Approving a command that will run in the sandbox](images/approval.png)

| Mode | |
|:--|:--|
| **Read only** | The default. Claude Code runs no commands. Codex runs commands without asking, in its own sandbox, where they can read all your files. It asks before it changes any. |
| **Edit files** | Also changes files without asking. Claude Code still runs no commands. Not available for Codex. |
| **Isolated commands** | Claude Code only. You approve each command. It runs in a sandbox with this workspace and no network. |
| **Unrestricted commands** | Claude Code: you approve each command, and it runs with all your permissions. Not available for Codex. |

- **If the sandbox is not available, isolated sessions do not start.** Nothing falls back to running without it.
- **Projects on Windows drives cannot use it.** Keep a copy inside WSL.
- **Offline means offline.** Install packages yourself first. `git status` and `git diff` work in the sandbox; commits are left to you.
- **An approved command may do anything within its limits**, whatever its text suggests. That includes reading secrets kept in the workspace, and what it prints goes to Claude.
- **Files that run by themselves are not kept**, such as `.git`, `.claude` or `.mcp.json`. For files that run when you use them, such as `package.json`, you get a warning. Changes that you approve for Codex follow the same rules.
- **A command that is stopped changes nothing.**
- **Only the command is isolated.** The agent itself runs normally. [ISOLATION.md](ISOLATION.md) has the details and the tests.

## Good to know

- **Conversations are kept in memory** and disappear when the supervisor stops, unless you choose "Save it" or turn on saving in Settings. Claude Code and Codex keep their own transcripts regardless.
- **Interrupting is not stopping.** Interrupting a Codex turn can leave its command running. The session shows what is still running; ending the process stops it.
- **Requests expire after 5 minutes** and count as declined. To wait longer, start with `limctl serve --approval-minutes 30`, or set `"approval_minutes": 30` in the configuration file. The agent waits too, up to 60 minutes. Approving takes two steps: open the review, then approve there. A review belongs to one request and can never approve another. Declining is immediate.
- **"Not reported by any agent"** in the file list means just that: it may be you, a command, or another program.

## API

Everything the dashboard does goes through `/api/v1`. As an observer, limctl answers only `/overview`, `/events`, `/quotas`, `/external-agents`, `/providers`, `/preferences` and signing in; everything else gets a 403. Send `Authorization: Bearer <token>`, using the token in `api-token` in the state directory (`~/.local/state/agent-supervisor`).

| Endpoint | |
|:--|:--|
| `GET /overview`, `/sessions`, `/sessions/{id}`, `/quotas`, `/attention`, `/approvals`, `/providers`, `/runtimes`, `/external-agents` | read |
| `GET /events?after=<seq>` | server-sent events about all sessions, without content |
| `GET /sessions/{id}/conversation`, `/conversation/stream` | one session's messages, once or live |
| `GET /sessions/{id}/files`, `/files/diff?path=` | workspace changes |
| `POST /sessions` | `provider`, `workspace`, `prompt`, optional `title`, `runtime`, and `access`: `read_only`, `workspace_write`, `isolated_commands` or `unrestricted_commands`. Codex accepts only `read_only` |
| `POST /sessions/{id}/continue` | `prompt`; resumes in a new process if needed |
| `POST /sessions/{id}/interrupt`, `/stop` | returns `requested`; confirmation arrives as an event |
| `POST /sessions/{id}/conversation/saving` | `save`: true or false |
| `GET /quotas/history` | readings of the last 7 days |
| `POST /quotas/{provider}/read` | asks `codex` or `antigravity` for its limits now |
| `POST /preferences` | `save_conversations`, `observe_claude_status` |
| `POST /approvals/{id}/review` | `digest`; returns `confirm`, which approving needs |
| `POST /approvals/{id}` | `digest`, `decision`: `approve_once` (with `confirm`) or `decline` |
| `POST /attention/dismiss` | `id` |

## Tests

```sh
cd supervisor && go vet ./... && go test ./...
```

Tests that need a sandbox, the real Claude Code or Node.js are skipped without them. Set `AGSUP_BWRAP`, `AGSUP_CLAUDE` and `AGSUP_NODE` to run them. The dashboard tests are skipped unless `node` is on `PATH`. See `internal/runtime/isolation_test.go`.

`scripts/test/full.sh` runs everything, also the tests on Windows and against an older release, and compares the installed limctl and the provider settings before and after. `scripts/test/upgrade.sh OLD NEW` tries two archives in folders of their own. No test starts if it could reach a real installation or provider folder.

For experiments with a real provider program, use `limctl-testenv` (`go build ./cmd/limctl-testenv`). It gives the experiment its own home and provider folders, refuses the default ones, and reports any default setting that changed. Never copy a login into another folder: when one copy is renewed, the other can stop working. Sign in there separately; a copy it recognises is refused.


```sh
limctl-testenv -profile /tmp/experiment -- limctl demo
```
