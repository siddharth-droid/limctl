# agctl

**Know your limits.** See how much of your Claude Code, Codex and Antigravity limits is left, when it resets, and which coding agents are running, on one local page.

![Limits of three agents on one time line](docs/images/limits.png)

- **Windows and WSL together.** Agents on both sides, on one page.
- **Honest numbers.** Every reading shows its age. An old, uncertain or missing number is never passed off as a current one.
- **Stays on your computer.** No telemetry, no account. It never reads your prompts, your code or your login files.
- **You approve what runs.** In its larger mode, agctl starts agents and asks you before a command runs.

**Alpha.** For Linux and WSL2 on 64-bit Intel or AMD. macOS and Windows without WSL do not work yet. Not affiliated with Anthropic, OpenAI or Google.

## Install

```sh
v=0.5.0-alpha.1
curl -LO https://github.com/siddharth-droid/agctl/releases/download/v$v/agctl-$v-linux-amd64.tar.gz
curl -LO https://github.com/siddharth-droid/agctl/releases/download/v$v/agctl-$v-linux-amd64.tar.gz.sha256
sha256sum -c agctl-$v-linux-amd64.tar.gz.sha256
tar xzf agctl-$v-linux-amd64.tar.gz
./agctl-$v-linux-amd64/install.sh
agctl observe
```

The installer copies one program to `~/.local/bin`, and on WSL a small Windows helper next to it. It needs no root and changes no settings. `agctl observe` prints an address and a sign-in code for your browser.

**Claude Code's limits need one more step.** Claude Code tells them only to its status line:

```sh
agctl claude-limits on             # Claude Code in this Linux
agctl claude-limits on --windows   # Claude Code on Windows, from WSL
```

It shows the exact change to Claude Code's `settings.json` and asks first. A status line you already have keeps its input and output. The numbers appear after the next answer in a terminal session.

To upgrade, install the new version the same way and start agctl again.

## What you see

| | Limits | Running agents |
|:--|:--|:--|
| **Claude Code** | after the step above, in terminal sessions with a Pro or Max plan | yes, and busy or idle if you turn that on |
| **Codex** | "Read now" asks the Codex installed in Linux or WSL, and the one on Windows, each with its own sign-in. No model runs. Accounts of organisations (Business, Enterprise and others) are not supported yet | yes |
| **Antigravity** | "Read now", only for Antigravity on Windows, from WSL | yes |

Every reading shows its age and source. A limit nobody reported is shown as missing, never as 0%. Notifications are off until you turn them on. Then they tell you once when a limit reaches a level you choose, and once when it resets, while the page is open.

`agctl observe` **cannot start, resume, control or approve anything.** For that there is a separate mode, `agctl serve`, see [the workspace](docs/WORKSPACE.md). To look at it with made-up data, without an account, run `agctl demo`.

## What it reads

| Reads | Does not read |
|:--|:--|
| names, paths, start times and versions of agent programs, and the folder of agents in Linux | command lines, environment variables or memory of programs |
| percentages and reset times from Claude Code's status line. To tell new numbers from repeated ones, also a scrambled mark for each session and how long it has waited for answers. The rest of what Claude Code passes along is dropped at once | prompts, answers, transcripts or your files |
| Codex's and Antigravity's own limit reports, when you ask | login files and tokens. Codex and Antigravity use their own login when asked |
| `statusLine` in Claude Code's settings file, when you use `claude-limits` | |

It sends nothing anywhere: there is no telemetry, and the page is only reachable from your computer. Readings are kept in `~/.local/state/agent-supervisor`, and for Claude Code on Windows in `%LOCALAPPDATA%\agctl`.

## Known limits

- **Claude Code does not say which account its limits belong to, or when they were measured.** Linux and Windows are shown apart, even if they use the same account. The time shown is when agctl received a number.
- **Several sessions can report different numbers**, because an idle session goes on repeating its last ones. agctl ignores repeats. If a limit is lowered before its reset, agctl follows with the next answer in a session it already knows. If it cannot tell which of two numbers is newer, it shows both as uncertain.
- **After switching accounts**, close the Claude Code sessions of the old one and use "Clear Claude readings", or `agctl claude-limits clear`. If the reset times do not fit together, agctl shows the latest numbers and says so. It cannot always notice a switch.
- **The panel in VS Code** probably does not run the status line, so it would not update the numbers. That is not tested. A terminal inside VS Code works.
- **A project can bring its own status line**, which then replaces yours, and agctl, in that project.
- On Windows, Claude Code needs Git for Windows for this. Without it, `claude-limits` changes nothing and says so.
- **Reading Codex on Windows makes Codex write to its own folder** (`.codex` in your Windows user folder): its log and databases, its built-in skills, and its sign-in if that needs renewing. agctl changes nothing there itself.
- **Codex in WSL and on Windows** are shown as one account only when a reading of both names the same one.
- The formats of Codex's and Antigravity's reports are not documented and may change.
- An agent that runs under another name can be missed.
- Notifications need the page to be open.

## Remove

```sh
agctl uninstall
```

This offers to put Claude Code's status line back exactly as it was, removes the programs, and says which data stays. `agctl uninstall --data` also deletes agctl's own data. If you edited the status line after agctl did, agctl leaves it alone and tells you.

If something goes wrong, `agctl claude-limits off` undoes the only change made outside agctl's own folders.

## Build it yourself

With Go 1.24, `scripts/release.sh 0.5.0-alpha.1` builds the archive and its checksum into `dist/`. Tests: `cd supervisor && go vet ./... && go test ./...`. [docs/CAPABILITIES.md](docs/CAPABILITIES.md) says what is proven, and how.

Bug reports are welcome, best with `agctl version` and without prompts, code or login codes. For security problems see [SECURITY.md](SECURITY.md).

## Licence

[MIT](LICENSE). The typefaces Geist, Geist Mono and Geist Pixel are under the SIL Open Font License. Claude, Codex and Antigravity belong to their owners.
