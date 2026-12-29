# Capability Matrix

Updated 2026-12-29. The columns are independent; a tick in one implies nothing about the others.

- **Implemented**: code exists in this repository.
- **Deterministic**: verified by offline tests here.
- **Live provider**: exercised through this product with a real authenticated provider.
- **Integrated**: reachable by running `limctl`.
- **Isolation verified**: enforcement confirmed from outside the sandbox with a positive control.

| Capability | Implemented | Deterministic | Live provider | Integrated | Isolation verified |
|:--|:--|:--|:--|:--|:--|
| Long-running supervisor, single instance, clean shutdown | yes | yes | yes | yes | n/a |
| Dashboard and local API | yes | yes, plus manual browser checks | yes | yes | n/a |
| API authentication, Host and Origin checks | yes | yes | n/a | yes | n/a |
| Start and stream Claude Code, Codex | yes | yes | yes | yes | n/a |
| Usage and quota tracking | yes | yes | yes | yes | n/a |
| Claude hook delivery | yes | yes | yes | yes | n/a |
| Secret redaction before storage | yes | yes, known patterns only | partly | yes | n/a |
| Interrupted-tool reconciliation | yes | yes | yes | yes | n/a |
| Codex turn interrupt. **Its running command is not stopped** | yes | yes | yes | yes | n/a |
| Codex resume | yes | yes | yes | yes | n/a |
| Codex follow-up prompt on a live process | yes | yes | no | yes | n/a |
| Claude resume | yes | yes | yes | yes | n/a |
| Claude turn interrupt | **no**, not offered by headless Claude Code | no | no | no | n/a |
| Stop an owned process | yes | yes | yes, both providers | yes | n/a |
| End and verify leftover child processes | yes | yes | partly: checked, but none were left | yes | n/a |
| Configuration file and `limctl setup` | yes | yes, `setup` checked by hand | n/a | yes | n/a |
| Codex file-change approval: approve once | yes | yes, also with the real Codex binary and a fake model | yes | yes | n/a |
| Codex file-change approval: decline, expiry | yes | yes, same | yes | yes | n/a |
| Codex command approval | **no**: requests to leave its sandbox are refused | yes, the refusal, with the real Codex | no | no | n/a |
| Codex writing modes ("Edit files", "Unrestricted commands") | **no**: turned off | yes, the refusal | no | no | n/a |
| Codex held to Read only, also when an old session continues | yes | yes, with the real Codex | no | yes | yes, judged on the host |
| Codex file changes that touch protected, outside or uncertain files are refused | yes | yes, with the real Codex | no | yes | yes, judged on the host |
| The user's own Codex rules, reviewer and servers cannot approve | yes | yes, with the real Codex and controls; hooks and plugins only switched off | no | yes | yes, except hooks and plugins |
| Claude command approvals: approve once, expiry | yes | yes, also with the real Claude binary and a fake model | yes | yes | **none**: approved commands are not isolated |
| Claude command approvals: decline | yes | yes, same | yes | yes | n/a |
| Approving through a review tied to the exact request | yes | yes, plus a browser check | yes, both providers | yes | n/a |
| Claude file tools confined to the workspace (`--restricted`) | provider's | yes, with the real binary and a fake model | no | yes | writes and reads outside refused |
| Live conversation: streaming, Markdown, tool cards | yes | yes, also with both real binaries and fake models | yes; increments measured for Codex only | yes | n/a |
| Opt-in conversation saving | yes | yes | yes | yes | n/a |
| File changes and diffs, with evidence of origin | yes | yes | yes | yes | n/a |
| Claude running commands in the sandbox, each approved | yes | yes, also with the real Claude binary and a scripted model | yes: approve, decline, no network | yes, needs bubblewrap | **yes**: 35 of 35 attacks blocked. The command only, not the agent |
| Claude running commands without isolation, each approved, only in a mode of its own | yes | yes, as above | yes | yes | **none**: they run with full user permissions |
| Crash recovery and process identity | yes | yes, with a killed supervisor | partly: killed with an idle Codex session | yes | n/a |
| Loop detection (alert only) | yes | yes | no | yes | n/a |
| Automatic loop intervention | **no** | no | no | no | n/a |
| Agents started elsewhere, in WSL (read-only) | yes | yes | yes: idle Claude Code and Codex | yes | n/a |
| Agents started elsewhere, on Windows (read-only) | yes | yes | yes: Claude Code, Codex, Antigravity | yes | n/a |
| Claude Code's own status for sessions started elsewhere, opt-in | yes | yes | yes, on Windows; not in WSL | yes | n/a |
| Codex limits on request, without a turn, in WSL or Linux | yes | yes | yes | yes | n/a |
| The same, on Windows | yes | yes: the real Codex signed out, a simulated one for readings | yes, against `/status` | yes | n/a |
| Codex in WSL and on Windows recognised as one account | yes | yes, simulated | **no** | yes | n/a |
| Codex accounts of organisations (Business, Enterprise and others) | **no**: refused | yes, the refusal, for every plan name Codex 0.179.0 knows | no | yes | n/a |
| Antigravity limits on request, without a turn | yes | yes | yes | yes | n/a |
| Claude limits without a session of limctl, through its status line, opt-in | yes | yes, also with the real Claude Code on Linux and Windows and a scripted model | **yes in a Windows terminal**, against `/usage`. WSL and VS Code: unknown | yes, `limctl claude-limits` | n/a |
| Conflicting Claude reports: repeats ignored, early resets followed, uncertain values marked, clearing | yes | yes, from orders seen with the real Claude Code | **no** | yes | n/a |
| Observer-only mode: cannot start, resume, control or approve | yes | yes, every route and the supervisor itself | n/a | yes, `limctl observe` | n/a |
| Limit alerts at a chosen level, and on reset | yes | yes | no | yes | n/a |
| Release archive, install, upgrade, uninstall | yes | yes, in disposable homes, also from `0.4.1-alpha.1` | install, and undo on both real settings files | yes | n/a |
| Quota history | yes | yes | yes, stored; under a day so far | yes | n/a |
| Browser notifications, opt-in | yes | yes, plus a browser check | shown by Windows; clicking a real one **not** verified | yes | n/a |
| Driver 0: Codex native sandbox | provider's | n/a | reported by live sessions | yes | partly, via `codex sandbox` |
| Driver 0: Claude native sandbox | provider's | n/a | no | no | no |
| Driver 1: bubblewrap, for whole agents | yes | yes | no | **no**: cannot be selected | **yes**, 30 of 35 actions blocked; 5 known gaps |
| Driver 2: bubblewrap, for single commands | yes | yes | yes | yes | **yes**, 35 of 35 |
| Files that run by themselves are kept out: isolated commands and Claude's file tools | yes | yes, also with the real Claude | no | yes | yes, judged on the host |
| The project's version wins if it changed while a command ran | yes | yes | no | yes | n/a |
| An interrupted copy is reported file by file | yes | yes, killed at 49 points | no | yes | n/a |
| Planted project settings do not run in limctl's sessions: Git, Claude, Codex | yes | yes, with both real programs | no | yes | yes, with controls |
| Warning about files that run when you use them | yes | yes | no | yes | n/a |
| Exact tool list for Claude, checked before first use | yes | yes, with a simulated extra tool | yes, the matching case | yes | n/a |
| Memory and process limits for isolated commands | yes, through systemd | yes | applied, not reached | yes | yes |
| Keeping experiments away from real logins (`limctl-testenv`) | yes | yes | yes, with the Claude login | separate program | n/a |
| Handoffs, remote control, running Antigravity or native Windows agents | **no** | no | no | no | no |

`CapabilityManifest` in `internal/schema` describes what a *provider* supports, not what this supervisor can do.

## What each provider lets us see

"Elsewhere" means a session limctl did not start.

| | Claude Code | Codex | Antigravity |
|:--|:--|:--|:--|
| Running, start time | yes | yes | yes |
| Version | yes | background service only | unavailable |
| Workspace, elsewhere | Windows: opt-in. WSL: yes | Windows: unavailable. WSL: yes | unavailable |
| Busy, idle or waiting, elsewhere | opt-in, `claude agents --json` | unavailable | unavailable |
| Tokens, elsewhere | unavailable | unavailable | unavailable |
| Tokens, managed | yes | yes | not managed |
| Account limits without a turn of limctl's | its status line, opt-in, in terminal sessions; no account, no time of measurement | `account/rateLimits/read`; not documented | `agy usage --json`; format not documented |
| Limits belong to | the account | the account | the account, per model group |
| Could be added by changing the user's settings | hooks, OpenTelemetry | hooks, `notify` | status line, hooks |

Claude's documentation says sessions open in other terminals do not appear in `claude agents` until they are sent to the background. Version 2.1.357 listed them anyway, so this may change. If it does, activity goes back to "Not known".
