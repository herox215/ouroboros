# Running Ouroboros in Docker

Ouroboros ships a pure-Go headless build (`make build-headless`) and a multi-stage
[`Dockerfile`](../Dockerfile) with [`docker-compose.yml`](../docker-compose.yml) for
running on a Linux server (such as `delphi`) without X11/Wayland, WebKit, GTK, cgo,
or Node.js.

## Quick Start

```sh
cp .env.example .env
# Edit .env: set OURO_WEB_USER and a strong OURO_WEB_PASSWORD (>= 8 characters)
docker compose up -d --build
docker compose ps   # waits until HEALTHCHECK ("ouro status --check") is healthy
```

Open `http://<host>:41340/login` in a browser and sign in with `OURO_WEB_USER` and
`OURO_WEB_PASSWORD`.

### Headless First-Start Bootstrap

On first start (when `/data/config.json` does not exist or is not yet servable),
Ouroboros initializes `/data/config.json` without an interactive TTY:

- **`OURO_NAME`** — Node display name (falls back to container hostname).
- **`OURO_WEB_ENABLED`** — `true` or `false`.
- **`OURO_WEB_PORT`** — HTTP port for the Web UI (default `41340`).
- **`OURO_WEB_USER`** — Login user name (required when Web UI is enabled).
- **Password (fail-closed; set exactly one on first start):**
  - `OURO_WEB_PASSWORD` — Plaintext password (minimum 8 characters), hashed
    immediately with Argon2id (`internal/web.Hash`) and **never** written in
    cleartext.
  - `OURO_WEB_PASSWORD_FILE` — Path to a mounted secret file (trailing `\r`/`\n`
    is stripped before Argon2id hashing), e.g. `/run/secrets/ouro_web_password`.
  - `OURO_WEB_PASSWORD_HASH` — Precomputed `argon2id$v=19$...` PHC hash, validated
    before saving.
- **Headless plugin defaults:** On a fresh container start, desktop-only
  plugins (`browser`, `computer`, `desktop`) are disabled by
  default in `config.json`, while `gui` (Web UI), `board`, `schedule`, `memory`,
  `mcp`, `files`, and `shell` remain active.
- **Restart persistence:** Once `/data/config.json` is servable, subsequent
  restarts preserve the existing configuration, password hash, and Web-UI changes
  even after `OURO_WEB_PASSWORD` is removed from `.env`.

### Configuring LLM Providers in the Web UI

`ouro serve` starts in **Web-UI Setup Mode** when the Web UI login is configured
and no LLM provider has been set up yet:

1. Sign in at `/login`.
2. Open **Options → Accesses** and add one or more providers (e.g. Custom
   OpenAI-compatible / LiteLLM, DeepSeek, ChatGPT, OpenCode Go, Claude Code).
3. Click **Use as default** (or assign distinct models per scope/agent under
   **Models** and **Agents**).
4. Thread chat, background sessions, and the Board Orchestrator start working
   immediately without restarting the container.

If you prefer pre-seeding an initial provider via environment variables on first
start, set `OPENAI_BASE_URL` / `OPENAI_API_KEY` (and/or `DEEPSEEK_API_KEY`) plus
optional `OURO_MODEL`.

## Persistent Volumes & SELinux

The container runs as non-root user `ouro` (`UID 1000`, `GID 1000`, configurable
via `OURO_UID` / `OURO_GID` build args) and uses two persistent volumes:

- `/data` (`OURO_HOME`) — `config.json`, `credentials.json`, SQLite conversation
  and memory history, task board, schedules, and logs.
- `/workspaces` (`OURO_WORKSPACES`) — Per-profile agent working directories, cloned
  Git repositories, and worktrees.

`docker-compose.yml` uses named Docker volumes (`ouro-data`, `ouro-workspaces`),
which work out of the box on SELinux-enforcing distributions (such as Fedora on
`delphi`). If you switch to host bind mounts on an SELinux host, add `:Z` and match
ownership to `1000:1000`:

```yaml
volumes:
  - ./data:/data:Z
  - ./workspaces:/workspaces:Z
```

## Networking: Gitea & LiteLLM

- **Reaching host services (LiteLLM / Gitea):** `docker-compose.yml` maps
  `host.docker.internal` to `host-gateway`. Inside the container or Web-UI provider
  setup:
  - LiteLLM on the same host: `http://host.docker.internal:4000/v1` (or LAN/Tailnet
    hostname such as `http://delphi.local:4000/v1` / `http://delphi:4000/v1`).
  - Gitea on the same host: `http://host.docker.internal:3000` (HTTP — used
    automatically for both the Forge API and authenticated Git `clone`/`fetch`/
    `push` via Ouro's stored forge accounts, with no manual credential helper or
    SSH key setup required).
- **Web UI port:** Headless operation needs only TCP port `41340` (`OURO_WEB_PORT`).

## Multi-Board Workflows, Git Worktrees & Host Gitea

In Docker, the persistent `/data` and `/workspaces` volumes, mandatory Git
worktree isolation, forge accounts, and host-gateway networking work together
out of the box (see [`docs/boards.md`](boards.md) for the full Multi-Board
reference):

1. **Add verified Forge accounts in the Web UI:**
   - Open **Options → Accounts** and add your `gitea`, `github`, or `gitlab`
     account(s).
   - For a Gitea instance running on the Docker host, set **Base URL** to
     `http://host.docker.internal:3000` (matching the `host-gateway` mapping in
     `docker-compose.yml`).
   - Ouro verifies the token live against `/api/v1/user` (or `/user` /
     `/api/v4/user`) and stores the secret token strictly in
     `/data/credentials.json`.
2. **Assign accounts to agents:**
   - Open **Options → Agents** and attach the verified forge account(s) to the
     agents allowed to write, comment, move tickets, or submit PR/MR reviews.
   - Write authorization is enforced statically and fails closed
     (`403 unauthorized`) if an agent has no assigned account for that board's
     platform and base URL.
3. **Connect a Gitea (or GitHub/GitLab) board:**
   - Create a board with `source: "gitea"`, `base_url: "http://host.docker.internal:3000"`,
     `repo: "owner/name"`, optional `project` (Gitea Project name/ID) or
     `lane_labels`, and `read_account` set to a verified Gitea account ID.
   - Board definitions persist in `/data/boards/boards.json` and sync/session
     state persists in `/data/boards/<boardID>/state.json`.
4. **Mandatory Git worktrees & automatic Forge-account Git auth under `/workspaces`:**
   - When an agent is dispatched on a ticket (via `@mention`, an optional
     trigger rule, or `board_run`) — or when any other working session targets a
     Git repository — Ouro auto-clones/fetches the repository into
     `/workspaces/<profile-id>/.ouro-boards/<boardID>/repo` and creates a
     per-ticket (or per-session) worktree at
     `/workspaces/<profile-id>/.ouro-boards/<boardID>/worktrees/<ticketKey>`.
   - **No manual Git credentials needed in the container:** `clone`/`fetch` use
     the board's `read_account` token, while `git push` inside the worker's
     `bash` session uses the acting agent's `AuthorizeActor` account token
     (supported for Gitea, GitHub, and GitLab). Tokens are passed strictly via
     process environment variables and an inline credential helper, redacted
     from output/errors, and never written to `.git/config`, remote URLs, or
     `/workspaces`.
   - **Grant write permission to the bot account:** Ensure the forge account
     assigned to the worker agent (e.g. `@ouro-bot`) has **write/push access**
     to the target repository on Gitea/GitHub/GitLab, otherwise `git push`
     fails closed with `HTTP 403`.
   - The base checkout (`repo/`) is statically write-protected by
     `internal/guard`, while concurrent tickets work independently in their own
     worktrees inside `/workspaces`.
   - Clean, pushed worktrees and their local branches are removed automatically
     once the session finishes (and at the latest on sync / terminal lane);
     dirty or unpushed worktrees are preserved and flagged `protected` with a
     visible reason until cleaned up manually. Orphaned worktrees (deleted
     tickets, removed boards, aborted sessions) are detected and cleaned or
     flagged on sync.

## Sandbox Behaviour in Containers (`OURO_SANDBOX`)

- **Default owner sessions & Board workers (`"sandbox": "none"` or unset):** The
  `bash` and `service` tools in `internal/plugins/shell` execute directly as the
  non-root `ouro` user inside the container.
- **Per-profile `Guard.Box` bash sandbox (`"sandbox": "box"`):** Profiles can
  opt into per-command filesystem, secret, `protectedBases`, and network
  isolation via `tools.h2a`, e.g.:
  `{"tool": "bash", "sandbox": "box", "network": true, "allow": ["/workspaces"], "deny": ["/workspaces/.env"]}`.
  `ouro serve` logs the configured bash sandbox mode at startup and surfaces it
  in the tool description and UI remarks.
- **`OURO_SANDBOX=container` (default in Docker):** Declares that the Docker
  container itself provides host isolation. `ouro serve` logs an explicit notice at
  startup. In `internal/sandbox`, unrestricted container commands run directly,
  while any restricted or network-isolated sandbox policy — including `bash` with
  `"sandbox": "box"` — **fails closed** (`sandbox.ErrRestricted`) rather than
  silently falling back to unsandboxed execution.
- **`OURO_SANDBOX=host` (nested `bubblewrap`):** `/usr/bin/bwrap` is preinstalled
  in the image. Because Docker's default seccomp/AppArmor profile blocks nested
  user/network namespaces (`Operation not permitted`), running `OURO_SANDBOX=host`
  with `"sandbox": "box"` without granting namespace permissions fails closed with
  a clear error (no silent fallback). To enable nested `bubblewrap` for
  `"sandbox": "box"`, set `OURO_SANDBOX=host` and uncomment `security_opt` and
  `cap_add` in `docker-compose.yml`.

## Healthcheck

The image configures:

```dockerfile
HEALTHCHECK CMD ["ouro", "status", "--check"]
```

`ouro status --check` exits `0` only when the local node holds its PID lock,
answers RPC requests on `ouro.sock`, and (when Web UI is enabled) serves HTTP `200`
on `/login`; otherwise it exits `1`.

## End-to-End Verification

Run [`scripts/docker-e2e.sh`](../scripts/docker-e2e.sh) on any Docker Compose host
(requiring `docker`, `docker compose`, and `python3`) to execute the full automated
smoke test:

```sh
./scripts/docker-e2e.sh
```

The script builds the multi-stage image, asserts non-root execution (`uid=1000`,
`gid=1000`) and installed tools, verifies fail-closed rejection of missing or weak
credentials, launches `ouro serve` in Web-UI Setup Mode via `docker compose`, waits
for `HEALTHCHECK` (`ouro status --check`) to become `healthy`, verifies Argon2id
password storage in `/data/config.json`, configures an OpenAI-compatible provider
and default model live through the Web-UI endpoints, completes a chat turn, and
recreates the container with `OURO_WEB_PASSWORD` removed to confirm full `/data`
persistence across restarts.
