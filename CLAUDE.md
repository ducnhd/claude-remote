# CLAUDE.md

## Project Overview

**Claude Remote** — a lightweight Go server that lets you control Claude Code CLI from your phone browser, anywhere over the internet. Also acts as an MCP server so Claude Code can trigger phone handoff.

**Core idea**: Mac runs a Go server that wraps Claude Code in a pseudo-terminal, exposes it via WebSocket, and provides a mobile-friendly chat UI. Phone reaches it through a Cloudflare Tunnel managed by the server itself (Tailscale/LAN still supported via `"tunnel": {"mode":"off"}`). Claude Code connects via MCP (localhost HTTP on port 8823) to generate handoff QR codes. Auth via one-time QR code scan, persistent JWT cookie (SameSite=Lax for cross-site QR scan compatibility). Auto-starts on Mac boot via launchd.

**Target**: Single user, single Mac. Personal tool, not a product. Windows 10 1809+/11 also runs it (ConPTY instead of a pty, Task Scheduler instead of launchd); screen video mode stays macOS only.

## Build & Run

```bash
make build          # Build binary
make run            # Build + run locally
make test           # Run all tests
make test-race      # Run all tests with the race detector
make install        # Build + sign + install binary and static/ to ~/bin + bootout/bootstrap launchd
make restart        # Reload the launchd service without rebuilding
make logs           # tail -f ~/.claude-remote/server.log
make uninstall      # Unload launchd + remove binary
```

### CLI Commands

```bash
claude-remote setup      # Generate secret + show QR code
claude-remote serve      # Start server (foreground)
claude-remote revoke     # Regenerate secret, invalidate all sessions
claude-remote install    # Install launchd plist + load
claude-remote uninstall  # Unload + remove launchd plist
claude-remote status     # Show running state, tunnel state, phone URL
claude-remote qr         # Print a pairing QR for the running server (alias: pair; does not touch the secret)
claude-remote doctor     # Diagnose every link in the connection chain and print fixes
claude-remote wake [x]   # Wake-on-LAN: list devices, or wake one by name (config "wake") or MAC
claude-remote version    # Print version
```

### MCP Registration (one-time)

```bash
claude mcp add --transport http -s user claude-remote http://127.0.0.1:8823/mcp
```

MCP uses port 8823 (HTTP, localhost only). The main web UI uses port 8822 (plain HTTP on loopback behind cloudflared, or HTTPS on all interfaces in `"mode":"off"`). The MCP listener always runs on `127.0.0.1:<port+1>`, with or without TLS, so MCP registration stays valid either way.

### Triggering Handoff

MCP tools are available globally in Claude Code. Just ask:
- "handoff to phone"
- "generate QR for phone"

Claude calls the `handoff` MCP tool and displays QR. The `claude-remote` skill (`.claude/skills/claude-remote/SKILL.md`) is copied to `~/.claude/skills/` by `make install` / `install.ps1`, so the phrases trigger it in every project.

## Architecture

```
Go binary (single process, two listeners when TLS active)
├── main.go        # CLI entry point (setup/serve/revoke/install/uninstall/status/qr/doctor)
├── paths.go       # Shared path safety: expandHome, resolvePath, pathWithin, withinAllowed
├── tunnel.go      # cloudflared supervisor: quick/named/off modes, URL detection, auto-restart
├── ratelimit.go   # Per-IP token bucket, clientIP/viaProxy/isSecureRequest helpers
├── doctor.go      # `doctor` checks + /local/status client
├── server.go      # HTTP/HTTPS server, routes, auth cookie helper (setAuthCookie),
│                  #   handoff endpoint, detectTailscaleHost, detectProto, dual-listener
├── mcp.go         # MCP Streamable HTTP handler (JSON-RPC), handoff + status tools
├── auth.go        # QR generation, token verify, JWT issue/validate, middleware,
│                  #   handoff tokens (15min expiry, one-time), auth logging
├── terminal.go    # WebSocket + pty: spawn claude in chosen dir or with --continue,
│                  #   pipe stdin/stdout via startIO(), ring buffer, multi-client broadcast
├── pty.go         # ptySession interface; pty_unix.go (creack/pty) / pty_windows.go (ConPTY)
├── platform_unix.go / platform_windows.go
│                  # fold (case rules), extra PATH dirs, setClipboard (pbcopy / Win32),
│                  #   wake/lock commands, doctor hints, install/uninstall (launchd / schtasks)
├── vnc.go         # /ws/vnc: byte pipe from noVNC to macOS Screen Sharing (127.0.0.1:5900),
│                  #   /api/clipboard: pbcopy so non-ASCII text can be pasted with ⌘V
├── video.go       # Screen video mode: runs claude-remote-screencap, relays its H.264 over
│                  #   WebRTC (pion, host candidates only), /api/screen/offer|stop|state
├── screencap/     # main.swift → claude-remote-screencap: ScreenCaptureKit + VideoToolbox
│                  #   H.264 (Constrained Baseline, real-time, keyframe ≤2s), geometry/lock events
├── workspace.go   # Several agent sessions (LiveSession = TerminalManager + state), optional git
│                  #   worktree per session (~/.claude-remote/worktrees, branch cr/<slug>), agents
│                  #   (claude + codex/opencode/gemini on PATH + config "agents"), SSE list, /local/hook
├── hooks.go       # --settings for Claude: hooks + statusLine → `claude-remote hook|statusline`
│                  #   (CLAUDE_REMOTE_SESSION/CLAUDE_REMOTE_HOOK env); plan usage store
├── push.go        # Web Push (VAPID keys + subscriptions in the data dir) for waiting/done
├── gitops.go      # Changes of a session: status, diff, commit (+push), drafted message, gh PR
├── schedule.go    # Automations: hourly/daily/weekly prompts that start a workspace session
├── wol.go         # Wake-on-LAN: magic packet to 255.255.255.255 + every interface's broadcast,
│                  #   /api/wol, `wake` CLI + MCP tool; only devices listed in config "wake"
├── files.go       # File browser API (read-only, allowlist, ~ expansion)
├── history.go     # Past Claude sessions of a folder, read from ~/.claude/projects/<dir>/*.jsonl
├── upload.go      # Phone photo upload → ~/.claude-remote/uploads (HEIC → JPEG via sips),
│                  #   Claude started with --add-dir on it
├── config.go      # Config loading/saving (~/.claude-remote/)
├── static/        # Web UI (vanilla HTML/JS/CSS, no build step)
│   ├── index.html # Three screens: folder picker → handoff selector → chat UI
│   ├── app.js     # WebSocket, hidden xterm.js, cell-by-cell rendering, 80ms debounce,
│   │              #   Vietnamese IME, handoff URL params, mode selector, auth error handling
│   ├── screen.html# Self-contained Mac screen viewer/controller (noVNC from CDN), key bar,
│   │              #   ⌘ modifier, Paste / Enter ↵ via /api/clipboard; video mode (<video> over
│   │              #   the noVNC canvas, fbUpdateRequest blocked, taps mapped to the framebuffer)
│   └── style.css  # Mobile-first dark theme
├── .claude/
│   └── skills/
│       ├── claude-remote/SKILL.md  # handoff skill (also installed globally) — calls MCP tools
│       ├── architecture.md # Component map + design rules
│       ├── auth-flow.md    # Pairing, handoff, cookie lifecycle
│       ├── deployment.md   # make install, signing, tunnel modes, troubleshooting
│       └── testing.md      # Test files + patterns
├── launchd/
│   └── com.claude-remote.plist  # __HOME__ placeholder, templated by `make install`
└── scripts/
    ├── install.ps1  # Windows `make install`: build, copy exe + static\ to ~\bin, register task
    └── named-tunnel.ps1 # Windows: latest release + cloudflared login/tunnel/DNS + named-mode config, one command
```

### Web UI Flow

```
Flow A: Direct access (no URL params)
  Screen 1: Folder Picker
  ├── Quick dirs: Desktop / Downloads / Documents
  ├── Browse subdirectories (auth error shown if no valid cookie)
  └── "Start Claude" → POST /api/claude/start {dir}
  ↓
  Screen 2: Chat UI (auto-attach if session already running)

Flow B: Handoff (URL params ?dir=...&mode=...)
  /handoff?token=xxx → validate → clear old cookie → set new cookie → redirect
  ↓
  Screen 3: Handoff Mode Selector (if mode=choose)
  ├── 🔗 Attach session — check status, auto-start if needed, connect WS
  ├── 📋 Continue session — POST /api/claude/start {resume:true}, connect WS
  └── 📁 Choose another folder — go to folder picker
  ↓
  Screen 2: Chat UI

Flow C: Mac screen (🖥 Screen button in the header → /screen.html)
  noVNC → /ws/vnc → 127.0.0.1:5900 (macOS Screen Sharing, ARD login in-browser)
  Text bar → POST /api/clipboard → pbcopy → ⌘V on the Mac
  Video mode: POST /api/screen/offer → claude-remote-screencap stream (SCK → H.264,
    length-prefixed Annex-B on stdout) → pion track → <video>; noVNC only sends input.
    Locked Mac → 409 / "locked" event → VNC, polling /api/screen/state until unlocked
    Taps: Screen Sharing's multi-display framebuffer layout is undocumented (Retina+4K →
    6864×2160, side by side, bottom-aligned), so the page calibrates: it moves the pointer
    to 2 framebuffer points per display and reads /api/screen/state's "cursor" back;
    the per-display map is cached in localStorage per display layout
```

### Data Flow

```
Phone browser (<textarea> → \r)
  ↕ WebSocket (wss:// via Cloudflare Tunnel → 127.0.0.1:8822; or Tailscale HTTPS in mode off)
Go server (terminal.go RingBuffer)
  ↕ pty (pseudo-terminal)
claude CLI (spawned in user-selected directory)
  ↕ output → hidden xterm.js → renderLine() → logical lines → native <pre>

Claude Code (MCP client)
  ↕ JSON-RPC over HTTP (port 8823, localhost only)
Go server (mcp.go)
  → tools: handoff (QR generation), status (session info)
```

### Key Design Decisions

- **Hidden xterm.js** — runs offscreen for ANSI processing; output extracted with colors into native `<pre>` for smooth mobile scrolling
- **Cell-by-cell rendering** — `renderLine()` iterates xterm cells directly (not `translateToString`) to avoid character/style misalignment; supports 256-color palette
- **Debounced sync (80ms)** — reduces flicker during Claude streaming output
- **Logical line joining** — wrapped lines joined into single logical lines for correct display at any screen width
- **Native `<textarea>` for input** — supports Vietnamese IME (Telex/VNI)
- **`\r` not `\n`** — PTY expects carriage return
- **Dynamic terminal cols** — calculated from screen width at runtime
- **Quick action buttons** — y/n/Enter/Esc buttons for mobile (impossible on touch keyboard)
- **Dual listener** — public :8822 for phone, loopback HTTP :8823 for MCP + pairing. Claude Code MCP client can't use Tailscale certs
- **Handoff tokens** — 15 min expiry (`handoffTokenTTL`), one-time, in memory. Setup tokens expire after 30 min (`setupTokenTTL`) and are compared in constant time
- **Component-wise path checks** — `pathWithin()` matches on path components, never a raw string prefix: `~/Desktop-secret` must not pass for allowed root `~/Desktop`, and an unresolvable root never matches everything
- **Session generation counter** — `TerminalManager.gen` invalidates goroutines of a stopped session so a restart is not torn down by the previous pty's exit handler
- **Per-connection write mutex** — gorilla/websocket panics on concurrent writes; both the pty broadcast and the request goroutine write, so each client carries its own mutex plus a 10s write deadline
- **Backlog replay is exclusive** — `outMu` serializes buffer append + broadcast + join-time replay, so a joining phone never sees duplicated or missing output. The browser resets its terminal on every `onopen` for the same reason
- **SameSite=Lax cookies** — QR scan opens from camera app (cross-site navigation); SameSite=Strict cookies get dropped on redirect. `setAuthCookie()` helper clears old cookie before setting new one
- **Static files public** — HTML/JS/CSS served without auth; only API endpoints and WebSocket require JWT. Prevents blank page when cookie expires
- **MCP localhost-only** — `/mcp` rejects non-loopback IPs
- **Absolute claude_path** — config.json must use absolute path (e.g., `/Users/you/.local/bin/claude`); launchd PATH may not include `~/.local/bin`
- **startIO() shared** — both StartInDir and StartWithResume use same goroutine pattern; process exit is logged
- **`childEnv()` for child processes** — launchd gives the server no `TERM`/`LANG` and a minimal `PATH`; passing `os.Environ()` straight through left the Claude TUI unable to read keystrokes and made `pbcopy` mangle non-ASCII. `childEnv()` fills `TERM=xterm-256color`, `COLORTERM`, `LANG=en_US.UTF-8` and prepends `~/.local/bin`, `~/bin`, Homebrew dirs to `PATH` (`%APPDATA%\npm` on Windows, where env names are matched case-insensitively via `fold()` so `Path` is not duplicated)
- **Windows: ConPTY** — `pty_windows.go` calls `CreatePseudoConsole` + `CreateProcess` directly (os/exec cannot attach a pseudo-console). Std handles are set to `INVALID_HANDLE_VALUE`: otherwise a child of a server whose stdout is a pipe/log file writes there instead of to the console, and NULL handles leave stdin closed. `.cmd`/`.bat` (npm's `claude.cmd`) run under `cmd.exe /d /s /c`. The output pipe never EOFs on process exit; `Close()` (ClosePseudoConsole) is what ends `Read`
- **Windows: auto-start** — Task Scheduler task `claude-remote` at logon, action `conhost.exe --headless claude-remote.exe serve --log <server.log>` (no console window; `--log` replaces launchd's stdout redirect). Task XML is written UTF-16LE for schtasks
- **Windows: paths** — `pathWithin` and dotfile component checks compare through `fold()` (upper-case on Windows), and a drive root `C:\` is handled like `/`
- **Windows: screen page** — `/api/claude/status` returns `"os"` (fetched before VNC connects); on `windows` the page uses Ctrl instead of ⌘, asks only for the VNC password, never starts video mode, and polls `/api/screen/state` (locked = `LogonUI.exe` running) to offer the unlock form, which sends Ctrl+Alt+Del then the password
- **Windows: job object** — `serve` puts itself in a KILL_ON_JOB_CLOSE job so cloudflared/claude die with it. `schtasks /End` only kills the headless conhost, so `install`/`uninstall` (`stopServer`) and `install.ps1` terminate the server process too
- **Inline TUI forced** — `claudeArgs` passes `--settings {"tui":"default"}` (also on `--continue`). The fullscreen TUI uses the alternate screen, which has no scrollback, so the phone could not scroll back
- **`Cache-Control: no-cache` on static** — `noStore()` wrapper; mobile Safari otherwise serves a stale `app.js` for months
- **Access log** — `accessLog()` logs every public request (`REQ ... → status`), its `statusRecorder` implements `Hijack` so WebSocket upgrades still work
- **`/local/pair` refuses while the tunnel is down** — returns 503 instead of minting a LAN-only QR
- **VNC bridge** — `/ws/vnc` only ever dials loopback `:5900`; both it and its upgrader enforce same-origin because the socket is authenticated by cookie alone. The macOS ARD login still happens end to end in noVNC
- **Clipboard paste instead of typing** — Screen Sharing drops Unicode keysyms, so Vietnamese typed key by key never arrives. `/api/clipboard` (POST, `application/json` only to force a CORS preflight, 64KB cap) runs `pbcopy` and the page sends ⌘V
- **Stable code signing** — Go signs ad hoc, so every rebuild re-triggers macOS folder / Full Disk Access prompts. `make install` signs with the `claude-remote-signing` identity (override `SIGN_IDENTITY`) when it exists
- **Workspace state comes from the agent, not from guessing output** — Claude sessions get hooks (SessionStart/UserPromptSubmit/PreToolUse → working; PermissionRequest, and Notification of type permission_prompt/elicitation_* → waiting; Stop/StopFailure → done; `idle_prompt` is ignored because it fires ~60s after Stop) through `--settings`, which adds to the user's hooks; other agents report with OSC 7501 or count as working while they print. Sessions live in memory: a restart ends them, their worktrees and branches stay on disk
- **Status line passthrough** — the `statusLine` set via `--settings` replaces the user's, so `claude-remote statusline` records `rate_limits` and then runs the user's own command from `~/.claude/settings.json` with the same stdin
- **Prompt after `--`** — `claudeArgs` ends with the variadic `--add-dir <dirs...>`, which swallowed a first prompt as a directory; `agentArgs` puts Claude's prompt after `--` and refuses a leading `-` for other agents
- **Stop kills the process group** — `pty.Start` uses Setsid, so `Kill` signals `-pid`; children that ignore SIGHUP (nohup, dev servers) no longer outlive a session or its deleted worktree
- **Credential blocklist** — `blockedIn` matches whole path components case-insensitively (macOS volumes are), multi-component entries like `.config/gh` as consecutive components, plus key files (`*.pem`, `*.key`, `id_*`); also applied to `/api/sessions` dirs
- **Git status uses `-z` + `gitRaw`** — `gitOut` trims, which ate the leading space of `" M path"`; `-z` keeps non-ASCII names unquoted so diffs of them work
- **Push guards** — Web Push endpoints must be FCM / Mozilla / Apple / WNS hosts (no SSRF); commit+push to the remote's default branch needs `allow_default` (the phone confirms first), and a PR from it is refused
- **Housekeeping** — uploads older than 30 days are pruned at start; a `.pending-token` expires 30 min after `setup` wrote it, not after the server read it
- **launchd reload = bootout + wait + bootstrap** — `launchctl load` on a loaded job keeps the old plist and `kickstart` then dies with EX_CONFIG(78); bootout is async, so wait for the label to disappear first

### Network

Default: cloudflared quick tunnel. The server spawns `cloudflared tunnel --url http://127.0.0.1:<port>`, scrapes the `*.trycloudflare.com` URL from its output, and restarts it with backoff if it dies. Cloudflare terminates HTTPS, so the Go server speaks plain HTTP and binds `127.0.0.1:8822` only; the loopback listener on `127.0.0.1:8823` carries MCP + pairing.

`"tunnel": {"mode":"named"}` runs a token-based named tunnel with a stable hostname. `"mode":"off"` restores the old behaviour: bind `0.0.0.0:8822`, use Tailscale/LAN, load TLS certs from disk (expired certs are now skipped with a warning instead of being served).

**Security consequences of tunnelling** (all handled, do not regress):
- Every request arrives from `127.0.0.1`, so a loopback check is *not* proof of a local caller. `/mcp`, `/local/pair` and `/local/status` live on the loopback mux only and additionally reject requests carrying proxy headers (`viaProxy`).
- `loopbackGuard` on that mux requires a loopback `Host` and rejects a non-loopback `Origin` (DNS rebinding, cross-site POST from a page open on the Mac).
- `/ws/term` keeps gorilla's default origin check; never make `CheckOrigin` return true (SameSite=Lax cookie + pty = RCE from any same-site page).
- The named-tunnel token goes to cloudflared via `TUNNEL_TOKEN`, never argv (visible in `ps`) or the log.
- The cookie's `Secure` flag comes from `X-Forwarded-Proto`, not from local TLS, or the browser silently drops it.
- `/auth/scan` and `/handoff` are rate limited per client IP (`CF-Connecting-IP`, trusted only from loopback).
- Cloudflare drops idle WebSockets, so the server pings every 30s and drops clients silent for 90s.

### Auth

- First time: `setup` (secret only) → `qr` asks the running server for a pairing URL → phone scans `/auth/scan` → JWT cookie (90 days, SameSite=Lax)
- Setup tokens are reusable until they expire (30 min): camera apps and link previewers prefetch the URL, and burning the token on that first fetch used to break pairing
- Cookies roll over: any request past a third of the JWT lifetime gets a fresh cookie, so a phone in regular use never re-pairs
- Handoff: MCP generates QR → phone scans `/handoff` → old cookie cleared → new JWT cookie
- Subsequent: cookie auto-authenticates
- Revoke: `revoke` → new secret → all cookies invalid → phone must re-scan QR. The running server re-reads `secret.key` when its mtime changes, so this takes effect without a restart
- `setAuthCookie(w, jwt)` — expires old cookie first, then sets new one (fixes stale cookie issue)

### Config

```
~/.claude-remote/
├── secret.key      # JWT signing secret (256-bit)
├── config.json     # port, allowed_dirs, claude_path (MUST be absolute),
│                   #   tunnel {mode: quick|named|off, bin, hostname, token},
│                   #   wake [{name, mac, broadcast?}] (Wake-on-LAN targets)
├── uploads/        # photos sent from the phone
├── sessions.json   # active device list
├── *.crt / *.key   # Tailscale TLS certificates (mode off only)
└── server.log      # stdout/stderr from launchd service
```

## API Endpoints

| Route | Method | Auth | Purpose |
|-------|--------|------|---------|
| `/auth/scan` | GET | No | QR token exchange → clear old cookie → set JWT → redirect / |
| `/health` | GET | No | Health check `{"status":"ok","version":"..."}` |
| `/mcp` | POST | Localhost | MCP Streamable HTTP (JSON-RPC) — handoff + status tools. **Loopback listener only** |
| `/handoff` | GET | Token | Handoff token exchange → clear old cookie → set JWT → redirect |
| `/local/pair` | POST | Localhost | Mint a pairing URL for `claude-remote qr` |
| `/local/status` | GET | Localhost | Runtime state for `claude-remote doctor` |
| `/api/claude/start` | POST | JWT | Start Claude `{"dir":"/path","resume":bool}` |
| `/api/claude/status` | GET | JWT | Session status `{"running":bool}` |
| `/api/files` | GET | JWT | List directory |
| `/api/files/read` | GET | JWT | Read file content |
| `/ws/term` | WS | JWT | Terminal WebSocket (binary I/O to pty) |
| `/ws/vnc` | WS | JWT + same-origin | noVNC ↔ macOS Screen Sharing (`127.0.0.1:5900`); 502 if Screen Sharing is off |
| `/api/wol` | GET/POST | JWT | GET lists config `wake` devices; POST `{"name"}` (JSON only) sends the magic packet. Unknown names → 404, so the phone can only wake configured machines |
| `/api/upload` | POST | JWT | Multipart images (≤10 files, 25MB) → saved paths for the prompt |
| `/api/sessions` | GET | JWT | `?dir=` past Claude sessions of that folder (transcripts) |
| `/api/sessions/messages` | GET | JWT | `?dir=&id=&limit=` messages of one past session |
| `/api/screen/wake`, `/lock` | POST | JWT | Wake the display / sleep it (locks with "require password immediately") |
| `/api/clipboard` | POST | JWT | `{"text":"..."}` (JSON only, ≤64KB) → `pbcopy` on the Mac |
| `/api/screen/offer` | POST | JWT + same-origin | `{"sdp","display"}` WebRTC offer → `{"sdp","geometry"}` answer; starts capture (one viewer at a time); 409 `{"locked":true}` when the Mac is locked |
| `/api/screen/stop` | POST | JWT + same-origin | Stop the video capture |
| `/api/screen/state` | GET | JWT | `{"locked","desktop","displays","cursor"}` from `claude-remote-screencap state` |
| `/api/live` | GET | JWT | Workspace sessions + available agents |
| `/api/live/start` | POST | JWT | `{"dir","agent","name","prompt","worktree"}` → new session (≤8) |
| `/api/live/stop` | POST | JWT | `{"id","remove","delete_worktree"}` (branch is always kept) |
| `/api/live/events` | GET | JWT | Server-Sent Events: the session list on every state change |
| `/ws/term?id=` | WS | JWT | Terminal of that session (default `main`) |
| `/local/hook` | POST | Localhost | Hook/status-line events from `claude-remote hook|statusline` |
| `/api/usage` | GET | JWT | Last `rate_limits` (5h / 7d) a Claude status line reported |
| `/api/push/key`, `/subscribe`, `/unsubscribe`, `/test` | GET/POST | JWT | Web Push; endpoints must be https |
| `/api/git/status`, `/diff`, `/commit`, `/message`, `/pr` | GET/POST | JWT | Changes of a session (`?id=` / `{"id"}`) |
| `/api/automations` | GET/POST | JWT | List; POST saves, or `{"action":"run"|"delete","id"}` |
| `/*` | GET | No | Static files (HTML/JS/CSS) |

### MCP Tools

| Tool | Input | Description |
|------|-------|-------------|
| `handoff` | `{dir: string, mode?: "attach"\|"continue"\|"choose"}` | Generate QR + URL for phone handoff (token expires 15min). `dir` must be inside `allowed_dirs`; query params are URL-escaped so paths with spaces/`&` work |
| `status` | `{}` | Service status, running session info, connected client count |
| `wake` | `{name?: string}` | Wake a configured LAN device; without `name`, list them |

## Code Conventions

- **Go 1.25+**, module `github.com/ducnhd/claude-remote` (single `package main`)
- **Short receivers**: `(s *Server)`, `(a *Auth)`, `(tm *TerminalManager)`
- **Error wrapping**: `fmt.Errorf("context: %w", err)`
- **No frameworks**: stdlib `net/http` + minimal deps
- **Frontend**: Vanilla JS, no build step. xterm.js and noVNC (`@novnc/novnc@1.5.0` ESM) from CDN. `screen.html` keeps its CSS inline so it lays out even if `style.css` fails
- **Security-first file browser**: allowlist dirs, block dotfiles, no write ops, reject `..`, symlink resolution
- **Additive changes**: new features use new routes/screens/methods; existing behavior stays untouched
- **Auth logging**: middleware logs denied requests with path + reason for debugging

## Dependencies

| Library | Purpose |
|---------|---------|
| gorilla/websocket | WebSocket server |
| creack/pty | Pseudo-terminal for Claude CLI |
| golang-jwt/jwt/v5 | JWT auth |
| skip2/go-qrcode | QR code in terminal + MCP handoff |

External: cloudflared (`brew install cloudflared`, default transport), Tailscale (only for `mode: off`), macOS Screen Sharing (only for the screen page), xterm.js + xterm-addon-fit + noVNC (CDN).

## Testing

```bash
go test ./... -v -count=1       # All tests
go test -race ./... -v -count=1 # With race detector
```

Test files: `auth_test.go`, `doctor_test.go`, `pty_unix_test.go`, `history_test.go`, `upload_test.go`, `video_test.go`, `wol_test.go`, `workspace_test.go`, `push_test.go`, `gitops_test.go`, `schedule_test.go`, `config_test.go`, `files_test.go`, `paths_test.go`, `ratelimit_test.go`, `terminal_test.go`, `tunnel_test.go`, `server_test.go`, `mcp_test.go`, `vnc_test.go`, `integration_test.go`, `platform_{unix,windows}_test.go`. Per-OS stand-ins for the claude process (`echoCommand`, `stubClaude`, …) live in `testcmd_{unix,windows}_test.go`; tests whose fakes are shell scripts call `skipWithoutSh`.

## Deployment

Local Mac only. Auto-starts on boot via launchd.

```bash
brew install cloudflared            # default transport (quick tunnel)

# One-time: stable signing identity so macOS keeps folder/FDA permissions
# across rebuilds (openssl + security import recipe in README)

make install                        # build, sign, copy binary + static/ to ~/bin,
                                    # template plist, bootout/bootstrap launchd
claude-remote setup                 # generate secret (first time only)
claude-remote qr                    # pairing QR for the live tunnel URL
claude-remote doctor                # if anything fails

# config.json: "claude_path" MUST be absolute, e.g. /Users/yourname/.local/bin/claude

# Register MCP (one-time, user scope — persists across all projects)
claude mcp add --transport http -s user claude-remote http://127.0.0.1:8823/mcp
```

`make install` copies `static/` next to the binary; the server serves `<binary dir>/static`, so skipping that step means UI changes never reach the phone.

Windows: `powershell -ExecutionPolicy Bypass -File scripts\install.ps1` does the same (build, copy to `~\bin`, `claude-remote install`). `winget install --id Cloudflare.cloudflared` for the tunnel; the screen page needs a VNC server on `127.0.0.1:5900`.

Tailscale (`"tunnel": {"mode":"off"}`) needs HTTPS enabled in the admin DNS page, then `tailscale cert <hostname>.ts.net` and the cert/key copied into `~/.claude-remote/`. The App Store app's CLI is sandboxed: run it without sudo and copy from `~/Library/Containers/io.tailscale.ipn.macos/Data/`
