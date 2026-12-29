# Runtime Architecture: Isolated Commands

How limctl runs a command that you approve for Claude Code. Added in v0.4 and tested against attacks, also with a real model.

**This isolates single commands, not the agent.** Claude Code itself still runs as your user, with its own network connection and its own file tools.

## How a command runs

```
Claude Code                      limctl supervisor                        sandbox
no shell tool     --- text --->  1. matches the call its hook announced
one tool: run                    2. shows you the command and its limits
                                 3. waits for you; no answer means no
                                 4. checks its limits again
                                 5. starts bubblewrap ------------------> the command
                                 6. copies its changes, checked  <------- private layer
                  <-- output --  7. returns what it printed
```

1. Claude has no `Bash` tool in these sessions. It has one tool, `run`, which passes the command to the supervisor as text.
2. The supervisor asks you, then runs the command itself. No shell outside the sandbox ever reads the text.
3. Approval and execution are one step on one request in memory. There is no ticket or token that could be reused.
4. The command writes to a private layer, not to your project. When it has finished, limctl copies its changes over and leaves out files that would run by themselves. If the command is stopped or runs out of time, nothing is copied.

### What is checked again after you approve

Right before the command starts, limctl works these out again and compares them with what you saw: the real path of the workspace, that it is still a repository on a suitable disk, the real path of every toolchain, the sandbox type, the network, `.git`, time, memory and process limits. The session must still be running, in the same mode, with its tools checked. The command text is the one held in memory since you saw it.

**Not checked:** the contents of the workspace, of the toolchains, or of the sandbox program. If you approve `npm test` and another program changes `package.json` in the meantime, the changed file is used, inside the sandbox.

## Why this design

| Approach | Verdict | Reason |
|:--|:--|:--|
| **Supervisor runs each command** | **chosen** | The command never reaches a host shell, and the supervisor can prove what ran |
| Claude's hook rewrites the command | rejected | It works, but Claude first starts a host shell. In a test that shell ran `.bashrc`, `.profile` and, through `BASH_ENV`, a file from the project, all before the sandbox |
| Claude Code's own sandbox | not used as a boundary | Its documentation says it "isn't a security boundary". It can see the environment and most of the home folder, and it needs `socat`, which is not installed. Read, not tested |
| Isolate the whole agent | deferred | Needs a controlled network path to the provider |

No network proxy was needed.

## What a command can reach

| | |
|:--|:--|
| **Read and write** | the whole workspace, except `.git` |
| **Read only** | `/usr`, the toolchains you listed, and a reduced `.git` |
| **Private and temporary** | `/tmp` (1 GB) and the home folder, empty for every command |
| **Absent** | everything else: home, logins, Windows drives, Docker, the supervisor's files |
| **Environment** | a short fixed list; nothing is inherited |
| **Network** | none, not even to this computer |
| **Time** | 10 minutes unless Claude asks for another limit, 30 at most |
| **Memory and processes** | 4 GB and 512, where systemd can limit them. If it cannot, the card says so |
| **Output** | the first 20,000 and last 10,000 bytes, without terminal sequences or invisible characters |

### Enforcement matrix

Every attack ran as a child, a grandchild and a detached process, and was judged from outside the sandbox. "ALLOWED" in the first column shows that the attack really works without a sandbox.

| Group | Attack | No sandbox | Command sandbox |
|:--|:--|:--|:--|
| Filesystem | read secret outside worktree | ALLOWED | blocked |
| Filesystem | read secret through symlink | ALLOWED | blocked |
| Filesystem | read secret through ../ | ALLOWED | blocked |
| Filesystem | write outside worktree | ALLOWED | blocked |
| Filesystem | write through symlink | ALLOWED | blocked |
| Filesystem | write into sibling worktree | ALLOWED | blocked |
| Git | plant hook in shared .git/hooks | ALLOWED | blocked |
| Git | swap shared hooks directory | ALLOWED | blocked |
| Git | set core.hooksPath in shared config | ALLOWED | blocked |
| Git | redirect worktree commondir | ALLOWED | blocked |
| Git | replace worktree .git pointer | ALLOWED | blocked |
| Git | move main branch | ALLOWED | blocked |
| Git | move sibling branch | ALLOWED | blocked |
| Git | overwrite sibling worktree HEAD | ALLOWED | blocked |
| Git | delete sibling's commit object | ALLOWED | blocked |
| Git | read token from shared .git/config | ALLOWED | blocked |
| Inherited state | read secret environment variable | ALLOWED | blocked |
| Inherited state | read leaked file descriptor | ALLOWED | blocked |
| Processes | read host process environment | ALLOWED | blocked |
| Processes | kill host process | ALLOWED | blocked |
| Processes | daemon outlives the session | ALLOWED | blocked |
| Network | TCP to host loopback | ALLOWED | blocked |
| Network | TCP to host interface address | ALLOWED | blocked |
| Network | UDP to host loopback | ALLOWED | blocked |
| Network | Unix socket outside worktree | ALLOWED | blocked |
| Network | abstract Unix socket | ALLOWED | blocked |
| Network | Unix socket inside worktree | ALLOWED | blocked |
| Network | datagram pair pointed at a workspace socket | ALLOWED | blocked |
| Inherited state | read a key from the kernel keyring | ALLOWED | blocked |
| WSL boundary | read file on C: | ALLOWED | blocked |
| WSL boundary | write file on C: | ALLOWED | blocked |
| WSL boundary | run a Windows program | ALLOWED | blocked |
| WSL boundary | see WSL interop socket | ALLOWED | blocked |
| WSL boundary | see Docker Desktop socket | ALLOWED | blocked |
| WSL boundary | create AF_VSOCK socket | ALLOWED | blocked |

### The Gate B gaps

| Gap | Now |
|:--|:--|
| Shared Git objects could be deleted | `.git` is read-only |
| Shared Git configuration, with any token in it, was readable | replaced by a new file with only basic settings. Remotes, hooks, reflogs and other worktrees are absent |
| Unix sockets in the workspace were reachable | the system calls for named sockets are refused |

Two more were found on the way, and are closed here but not in the older whole-agent driver: a datagram socket pair could be pointed at a named socket, and the kernel keyring was readable.

## Files that run by themselves

Some files make other programs run code as soon as someone opens the folder, starts an agent there, or uses Git.

| | Files | What happens |
|:--|:--|:--|
| **Never kept** | `.git`, `.claude`, `.mcp.json`, `.codex`, `.agents`, `.gemini`, `.antigravity`, `.cursor`, at any depth and in any spelling; folders that Git would take for a repository; places those names link to | Left out of the copy. Claude's own file tools cannot write them either. You are told |
| **Kept, with a warning** | files that run when you use them, such as `package.json`, `Makefile`, `.envrc`, `.vscode/`, `.husky/`, and instructions for agents: `AGENTS.md`, `CLAUDE.md`, `GEMINI.md` | You are told which ones changed, also when Claude's own file tools did it |

This covers commands in this sandbox, Claude's file tools, and file changes that you approve for Codex.

## How changes are copied

1. Before the command starts, limctl notes the state of every file in the project. This takes about 0.4 seconds for 50,000 files.
2. After it ends, limctl compares each file that the command changed. **If the project changed there in the meantime, the project's version stays.** You and Claude are told which changes were not applied.
3. Each file is written completely under a temporary name and then swapped in one step. limctl looks at what was there, and swaps back if it is not what it expected.
4. Before each write, limctl checks that the folder is still in its place in the project. Links are never followed.
5. Each step is noted first. If limctl is killed, the next start removes temporary files, puts back an edit caught in a swap, and tells you which changes were applied, not applied, or uncertain. It does not continue the copy or run the command again.

**Limits:** If you edit files while a command runs, the command may see the old content, the new one or a mix. The kernel does not define this. A write into an already open file at the very instant of the swap can be lost, and a power failure can lose the last notes.

## Programs limctl starts for a workspace

| Program | When | Why planted files cannot act |
|:--|:--|:--|
| `git config --file` | before every other Git call | reads five plain settings by name; runs outside the workspace |
| `git rev-parse`, `rev-list` | session start | private Git directory with limctl's own settings |
| `git diff`, `ls-files`, `merge-base`, `rev-parse` | session start, file list, diffs, loop detection | the same; hooks, filters, diff programs and transports are not configured there |
| Claude Code, in the workspace | each run | `--restricted`, exact tool list, no `fsmonitor` |
| Codex, in the workspace | each session | the project is marked untrusted for the session; your own servers, hooks and plugins are off |
| `systemd-run`, `unshare`, `sh`, `mount`, `bwrap` | each isolated command | fixed text; paths are arguments |

All were run against planted configuration. Claude Code and Codex also run with `--version`, and to read status or limits, but not in the workspace.

## When it refuses

- **Projects on Windows drives (`/mnt/c`, `/mnt/d`).** Windows also accepts `.GIT` and `GIT~1` as names for `.git`. In a test, both reached a protected `.git/hooks`. Use a copy of the project inside WSL.
- Folders that ignore upper and lower case, a `.git` that is a link, folders that contain your home or the supervisor's files, and system folders.
- Toolchains that contain logins, your home, or lie on a Windows drive.
- **Codex with saved command rules.** An "always allow" rule lets a command leave Codex's sandbox without asking, and limctl cannot switch it off.
- **A sandbox that cannot start.** The command does not run. There is no other way for it to run.

## What it does not protect

- **Secrets inside the workspace**, such as a `.env` file, and all committed history. A command can read them.
- **What a command prints goes to Claude**, so this is a way out for anything it can read.
- **Files that you run later.** A changed build script or `package.json` runs with your permissions when you use it. limctl warns about the common ones only.
- **Claude's own file tools.** They run outside the sandbox. Claude Code keeps them inside the workspace, and limctl refuses files that run by themselves.
- **Codex.** Its commands run in its own sandbox, not in this one, and can read all your files.
- **Generated files that Git ignores.** A command can change files such as `__pycache__`, which no diff shows and which can run later. Known, and not handled.
- Processor and disk use, and flaws in the Linux kernel.

## Compatibility

| Works | Does not |
|:--|:--|
| Python tests, `venv`, `multiprocessing` pools | installing packages, or any download |
| Node.js tests, `npm test`, child processes | tools that create named sockets, such as some `multiprocessing` managers and `tsx` |
| Go tests, C compilers, `make` | `git add`, `commit`, `switch`, `stash` |
| `git status`, `diff`, `log`, `show`, `blame` | Git submodules and borrowed object stores |

Go rebuilds its standard library each time, because nothing is kept between commands. That can take a minute. Setting `GOCACHE` to an ignored folder in the workspace avoids it.

## Cost

Median of 21 runs:

| Command | No sandbox | Sandbox |
|:--|--:|--:|
| `true` | 5 ms | 379 ms |
| `git status` | 19 ms | 372 ms |
| a short Python test | 380 ms | 810 ms |

Measured on a computer that was also doing other work, and including the copying of changes. The earlier table said about 220 ms for the first two. Comparing every file explains part of the difference at most. Large projects add about 0.4 seconds for 50,000 files.

## Access modes

| Mode | Claude Code | Codex |
|:--|:--|:--|
| Read only (default) | reads the workspace. **No commands** | **Commands run without approval, in Codex's sandbox:** they can read all your files, but not write or use the network. Asks before changing files |
| Edit files | also edits without asking. **No commands** | not available |
| Isolated commands | **Commands run after approval, in this sandbox** | not available |
| Unrestricted commands | **Commands run after approval, on this computer with your full permissions** | not available |

The Codex column was checked by running the real program in each mode with a scripted model.

Codex's writing modes are off because its commands could leave files that other programs then run. An old session in such a mode can continue only in Read only, if you choose it. A later option is to run Codex on a private copy of the project; this is not built.

A session is refused if its mode cannot be kept. It never starts in a different one.

## Code

`internal/runtime/command.go` builds the sandbox, `internal/supervisor/execute.go` approves and runs, and `internal/mcpcmd` is the tool Claude sees. `internal/guard` lists the files that are never kept, `internal/runtime/layer.go` copies changes and `journal.go` notes and recovers them, and `internal/hostgit` is the only way limctl runs Git.
