# Multi-Board Guide

Ouroboros supports multiple task boards simultaneously — local JSON boards,
folder-per-lane Markdown boards, and remote Git forge boards on **Gitea**,
**GitHub**, and **GitLab**. Every board shares one unified service, dynamic
lanes, per-agent platform authorization, passive-by-default synchronization
with proactive `@mention` listening, optional trigger rules, and mandatory
Git worktree isolation.

---

## 1. Architecture Overview

### Single Source of Truth (`board.Service` over `ouro.sock`)

All board and forge-account operations flow through a single `board.Service`
(`internal/board`) hosted by the running node and exposed over its Unix domain
socket (`ouro.sock`) as JSON HTTP endpoints (`/boards/...`, `/accounts/...`):

```text
Chat Tools (internal/plugins/board) ──┐
TUI /board Screen                     ├──► board.Service (Single Source of Truth)
Web UI & Desktop GUI (plugins/gui) ───┘      ├── ConfigStore  (<OURO_HOME>/boards/boards.json)
   └─ standalone GUI dials ouro.sock         ├── RuntimeStore (<OURO_HOME>/boards/<id>/state.json)
                                             ├── Registry     (local | markdown | gitea | github | gitlab)
                                             ├── accounts.Store (credentials.json)
                                             └── worktree.Manager (<OURO_WORKSPACES>/.../.ouro-boards)
```

- **No duplicated logic:** Chat tools, the `/board` terminal screen, the Web UI
  (`/api/boards`, `/api/board/*`, `/api/accounts`, `/api/account/*`), and the
  desktop GUI all invoke the same `board.Service` API. Inside `ouro serve`, the
  GUI talks to the in-process `*board.Service`; a standalone desktop GUI process
  dials `ouro.sock` via `board.Client` (sending the `Ouro-Profile` header when
  targeting a profile).
- **Strict separation of external ticket data vs. local runtime state:**
  - **Board configurations** live in `<OURO_HOME>/boards/boards.json`
    (`board.ConfigStore`).
  - **Local Ouro runtime metadata** lives in
    `<OURO_HOME>/boards/<boardID>/state.json` (`board.RuntimeStore`) and holds:
    - `cursor`: incremental sync state (`since`, `etag`, provider-specific
      `extra` snapshot).
    - `lanes` and `items`: cached snapshot of the latest sync.
    - `seen_events`: bounded event deduplication map (default cap: `4096`
      entries, evicting oldest entries first).
    - `sessions`: `AgentSession` records keyed by `<itemID>:<agentID>`
      (`session_id`, `last_active`, `summary`, `worktree_path`, `branch`,
      `active`).
    - `worktrees`: `WorktreeState` records keyed by `item_id` (`path`, `branch`,
      `repo_dir`, `protected`, `protection_reason`).
  - External ticket stores (Gitea, GitHub, GitLab, Markdown files, or local
    `board.json`) are **never** polluted with Ouro session IDs, sync cursors,
    or worktree metadata.

---

## 2. Platform Accounts & Agent-Account Permissions

Remote boards (`gitea`, `github`, `gitlab`) separate **reading/syncing** a board
from **acting/writing** as a specific agent.

### Adding and Verifying Forge Accounts

Forge accounts are managed by `internal/accounts` (`accounts.Store`) and can be
added, renamed, or removed in the Web UI / GUI (**Options → Accounts**) or via
the `ouro.sock` `/accounts` endpoints:

| Platform | Default `base_url` | Verification Endpoint | Auth Header |
| --- | --- | --- | --- |
| `gitea` | *(required)* | `GET <base_url>/api/v1/user` | `Authorization: token <token>` |
| `github` | `https://api.github.com` | `GET <base_url>/user` | `Authorization: Bearer <token>` |
| `gitlab` | `https://gitlab.com` | `GET <base_url>/api/v4/user` | `PRIVATE-TOKEN: <token>` |

- **Live verification on add:** Every new account token is verified live against
  the platform's `/user` endpoint before saving, resolving its canonical
  `username`, `user_id`, and `display_name`. Rejected tokens fail with
  `accounts.ErrUnauthorized`.
- **Secret isolation:** Tokens are stored **only** in `credentials.json`
  (`credentials.Store`) under the `forge:<platform>` provider namespace (so they
  never collide with LLM provider accesses). Non-secret metadata is returned to
  UIs; tokens are never written to `config.json` or `boards.json`.
- **Cascading removal:** Removing an account deletes it from `credentials.json`
  and automatically strips its ID from every agent in `internal/agents`.

### Assigning Accounts to Agents & Static Fail-Closed Authorization

Each agent in `internal/agents` (the default `thread` agent and any custom
agents) can be assigned one or more verified forge account IDs in its
`accounts` list (**Options → Agents**).

- **Reserved system agents:** System agents such as `archivist` cannot be
  assigned forge accounts (`agents.ErrArchivistAccounts`) and cannot act on
  boards.
- **Static fail-closed write guard (`accounts.Store.Authorize`):** Before any
  remote write (`CreateItem`, `EditItem`, `MoveItem`, `CommentItem`), code
  review operation (`GetReviewDiff`, `ListReviewComments`, `SubmitReview`,
  `CreateReview`), trigger rule save (`SaveRule`), or worker session dispatch,
  `board.Service.AuthorizeActor` verifies that the acting agent holds an
  assigned account matching both the board's `source` platform and normalized
  `base_url`.
  - If no matching account is assigned, the operation **fails closed** with
    `accounts.ErrUnauthorized` (HTTP `403`, `code: "unauthorized"`).
  - Ouro never silently falls back to `read_account` or another agent's token.
- **Local `@<agent-slug>` handles (`accounts.LocalHandle`):** On `local` and
  `markdown` boards, agents do not need forge accounts. Ouro derives a
  deterministic lowercase handle from the agent's display name (or the profile
  name for `thread`, falling back to the agent ID) using only `a-z`, `0-9`, and
  hyphens — for example, `"Code Reviewer"` becomes `@code-reviewer`. Mentions on
  local and Markdown boards match both the derived local handle and the agent
  ID.

---

## 3. Board Sources & Dynamic Lanes

All 5 board sources implement `board.Backend` (`Sync`, `Create`, `Edit`, `Move`,
`Comment`). Remote forge backends additionally implement `board.ReviewBackend`
(`GetReviewDiff`, `ListReviewComments`, `SubmitReview`, `CreateReview`).

Board configurations (`BoardConfig` in `boards.json`) share these core fields:

| Field | Used By | Description |
| --- | --- | --- |
| `id` | All | Filesystem-safe board ID (`[a-zA-Z0-9][a-zA-Z0-9._-]*`) |
| `name` | All | Human-readable display name |
| `source` | All | `local`, `markdown`, `gitea`, `github`, or `gitlab` |
| `path` | `markdown` | Root directory containing lane subfolders |
| `base_url` | `gitea`, `github`, `gitlab` | Forge base URL (required for `gitea`; optional for self-hosted GitHub/GitLab) |
| `repo` | `gitea`, `github`, `gitlab` | Repository or project path (`owner/name`, or nested GitLab group path) |
| `project` | `gitea`, `github`, `gitlab` | Optional native Project / Issue Board ID or name |
| `read_account` | `gitea`, `github`, `gitlab` | Verified account ID used for read-only incremental sync |
| `workspace` | All | Optional local Git repository path (remote boards auto-clone if omitted) |
| `lane_labels` | `gitea`, `github`, `gitlab` | Optional `lane_id -> label` mapping when not using a native project board |
| `listen_mentions` | All | Listen for `@mentions` on sync (defaults to `true` when omitted) |
| `rules` | All | Optional list of `TriggerRule` entries |

### `local` — Local JSON Board

- Stored atomically at `<OURO_HOME>/boards/<boardID>/board.json`.
- **Dynamic lanes:** Initializes with the 5 default lanes (`new`, `ready`,
  `progress`, `blocked`, `done` with `done` marked `terminal: true`). Lanes can
  be added, renamed, reordered, or removed (when empty) via `SetLanes`.
- **Automatic legacy migration:** On startup, if `boards.json` is empty and a
  legacy `<OURO_HOME>/board.json` exists, `board.MigrateLegacy` automatically
  registers a `"local"` board (`Local Board`) and losslessly imports all
  tickets, notes, `NextID`, and legacy metadata (`Directory`, `Blocked`,
  `Result`) into the new store.

### `markdown` — Folder-per-Lane Markdown Board

- Each non-hidden subfolder under `path` is a lane containing human-readable
  ticket files named `<id>-<slug>.md`:
  ```text
  board/
  ├── board.yaml          # optional: lane order, display names, terminal flags
  ├── backlog/
  │   └── 1-add-oauth.md
  ├── in-progress/
  │   └── 2-fix-parser.md
  └── done/
      └── 3-release-v2.md
  ```
- **Optional `board.yaml`:** Controls lane order, display names, and `terminal`
  status. Any additional folders not listed in `board.yaml` are auto-discovered
  alphabetically; folders named `done`, `closed`, or `archive` default to
  `terminal: true`.
  ```yaml
  lanes:
    - id: backlog
      name: Backlog
    - id: in-progress
      name: In Progress
    - id: done
      name: Done
      terminal: true
  ```
- **Ticket format:** YAML frontmatter (`id`, `title`, `created`, `updated`,
  `author`, `labels`, `branch`, `review_url`), Markdown body, and an optional
  `## Comments` section:
  ```markdown
  ---
  id: 1
  title: Add OAuth login
  created: 2026-01-15T10:00:00Z
  updated: 2026-01-15T12:30:00Z
  author: "@ouro"
  labels: [auth, backend]
  ---

  Implement OAuth2 login flow.

  ## Comments

  ### @reviewer · 2026-01-15T12:30:00Z [id:c-1]

  @coder please add PKCE support.
  ```
- Moving a ticket atomically updates the file and renames it into the target
  lane folder. Sync hashes all lane files into an `ETag` to detect external
  edits, new files, folder moves, and new comments.

### `gitea`, `github`, and `gitlab` — Remote Git Forge Boards

- **Incremental sync via `read_account`:** Every remote board syncs using its
  configured `read_account` token with conditional `If-None-Match` (`ETag`)
  headers, timestamp filtering (`since` on Gitea/GitHub, `updated_after` on
  GitLab), and `Link`-header pagination. Unchanged `304 Not Modified` responses
  skip unnecessary work.
- **Native Project Boards + Label-Lanes fallback:**
  - **Gitea:** When `project` is set, resolves columns from Gitea Projects
    (`/api/v1/repos/{owner}/{repo}/projects`). Without `project`, falls back to
    `lane_labels` (or default `open` / `closed` lanes).
  - **GitHub:** When `project` is set (GitHub Projects v2 node ID), queries and
    updates the `"Status"` `ProjectV2SingleSelectField` via GraphQL. Without
    `project`, falls back to `lane_labels` (or default `open` / `closed`).
  - **GitLab:** When `project` is set (Issue Board ID or name), resolves lists
    from `/api/v4/projects/{path}/boards`. Without `project`, falls back to
    `lane_labels` (or default `opened` / `closed`).
- **Linked PRs/MRs & generic Review tools:**
  - Sync attaches linked Pull Requests / Merge Requests (`number`, `title`,
    `state`: `open`/`merged`/`closed`, `head_branch`, `base_branch`,
    `check_state`: `pending`/`success`/`failure`/`unknown`) to each item.
  - Agents and the owner use the same review tools across all three forges:
    `review_read` (diff + review/inline comments), `review_submit` (`comment`,
    `approve`, or `request_changes` with optional file/line `comments`), and
    `review_create` (open a PR/MR linked to a ticket).

---

## 4. Proactive `@mention` Listening, Prompt-Cache Window & Optional Trigger Rules

### Passive Sync by Default

The board engine (`internal/plugins/board`) syncs all configured boards on a
1-minute interval (`defaultSyncEvery = 1m`) and on demand (**Sync now** in the
UI or `/board` TUI). By default, syncing updates local board views without
spawning unsolicited background work.

### `@mention` Routing

When `listen_mentions` is `true` (the default), Ouro inspects newly detected
board events (new items, comments, etc.) for `@handle` mentions:

- **Safe parsing & deduplication:** `board.ExtractMentions` extracts unique
  lowercase `@handles` while ignoring email addresses (such as `foo@bar.com`).
  Every event is deduplicated via `BoardEvent.DedupKey()` in
  `RuntimeStore.SeenEvents`.
- **Self-trigger protection:** `board.IsSelfEvent` ignores events authored by
  the target agent's own remote `user_id` or `@handle`, preventing feedback
  loops.
- **Target resolution (`board.MatchMentionedAgents`):**
  - Remote boards match `@username` against the forge accounts assigned to each
    agent for that platform and `base_url`.
  - Local and Markdown boards match the agent's local `@<slug>` handle and
    agent ID.
- **Dispatch behavior:**
  - **`thread` agent:** Sends a concise notification to the main thread
    (`sessions.Notify`) with the board name, ticket key, lane, trigger reason,
    author, excerpt, linked PR/MR status, and tool hints (`board_read`,
    `ticket_comment`).
  - **Custom agent:** Verifies static authorization (`AuthorizeActor`), prepares
    the ticket's Git worktree (if Git-backed), and runs or steers an isolated
    work session (`sessions.RunWork`, 4-hour timeout) with board-scoped worker
    tools (`board_read`, `ticket_edit`, `ticket_move`, `ticket_comment`,
    `review_read`, `review_submit`, `review_create`) and without interactive
    `user_question`.

### Prompt-Cache Warm-Session Window (~30 Minutes)

Each `(itemID, agentID)` pair is tracked in `RuntimeStore.Sessions`:

- **Within `DefaultWarmWindow` (30 minutes):** If the agent's previous work
  session for that ticket was active within the last 30 minutes and is still
  reachable, follow-up `@mentions`, matching trigger rules, or `board_run` calls
  steer the update directly into the warm session via `sessions.TellWork`,
  preserving context and maximizing LLM prompt-cache hits.
- **After 30 minutes (or once ended):** Ouro starts a fresh isolated work
  session seeded with a compact structured snapshot (`sessionSnapshotText`):
  ticket title, worktree path and branch, one-line summary of the previous run,
  ticket description, linked PRs/MRs, the 6 most recent comments, and the new
  instruction.

### Optional Trigger Rules

For teams that want automated reactions beyond `@mentions`, each board supports
optional `TriggerRule` entries:

```json
{
  "id": "review-ready",
  "name": "Review PRs entering Review",
  "enabled": true,
  "event": "lane_enter",
  "lane_id": "review",
  "agent_id": "reviewer",
  "prompt": "Inspect the linked PR diff, run tests in the worktree, and submit a review."
}
```

- **Supported events:** `lane_enter`, `item_created`, `review_updated`,
  `comment`.
- **Optional lane filter:** Set `lane_id` to match only a specific lane, or
  leave it empty to match all lanes.
- **Authorization check on save:** `SaveRule` verifies that `agent_id` exists
  and is statically authorized for the board before persisting.
- **Identical editing in Chat and UI:** Rules can be managed identically via
  Owner Chat Tools (`board_rule_list`, `board_rule_save`, `board_rule_toggle`,
  `board_rule_delete`) or inline at the top of each board in the Web UI /
  Desktop GUI.

### Chat Tools & `/board` TUI Screen

**Owner thread tools** (all `OwnerOnly`, `ThreadOnly`):

| Tool | Purpose |
| --- | --- |
| `board_list` | List configured boards with source, repo/path, `mentions`, and rule count |
| `board_read` | Read a board (optionally filtered by `lane` or `has_review`) or one `ticket` in full |
| `ticket_create` | Create a ticket (auto-creates a default `local` board if none exist) |
| `ticket_edit` | Edit a ticket's `title`, `body`, or `labels` |
| `ticket_move` | Move a ticket to another `lane` |
| `ticket_comment` | Post a comment on a ticket |
| `review_read` | Read a PR/MR diff and review comments on a remote board |
| `review_submit` | Submit a `comment`, `approve`, or `request_changes` review (with optional inline comments) |
| `review_create` | Open a new PR/MR linked to a ticket |
| `board_run` | Manually start or continue a warm isolated work session for an agent on a ticket |
| `board_rule_list` | List trigger rules on a board |
| `board_rule_save` | Create or update a trigger rule on a board |
| `board_rule_toggle` | Enable or disable a trigger rule |
| `board_rule_delete` | Delete a trigger rule |

**Worker session tools** (scoped to the worker's `(boardID, agentID)` so every
write is authorized as that agent): `board_read`, `ticket_edit`, `ticket_move`,
`ticket_comment`, `review_read`, `review_submit`, `review_create`.

**Terminal UI (`/board`):** Displays the selected board's dynamic lanes, items,
linked reviews, worktrees, and active sessions, with actions `next board`,
`next ticket`, `previous ticket`, and `sync now`.

---

## 5. Mandatory Git Worktrees & Forge-Account Git Authentication

Whenever work runs on a Git repository — whether via a board (`@mention`,
trigger rule, or `board_run`) or any other working session (`RunWork`,
`RunScheduled`, or thread-started / directory-bound sessions) — Ouro isolates
it into a dedicated Git worktree with its own branch via `internal/worktree`
(`worktree.Manager`). The base checkout is never modified directly.

When no worktree is possible (for example, a `local` or `markdown` board
without a Git `workspace`, or a session directory that is not a Git
repository), Ouro records and displays an explicit notice (`no worktree: …`) in
the ticket and session views.

### Automatic Git Authentication (`internal/gitauth`)

Remote forge boards (`gitea`, `github`, `gitlab`) authenticate Git over
HTTP/HTTPS automatically using the verified forge accounts already stored in
`credentials.json` — no manual Git credential helpers, `.git-credentials`, or
SSH keys are required:

| Operation | Account Used | Platform HTTP Username Schema |
| --- | --- | --- |
| Base checkout `git clone` / `git fetch` | Board `read_account` | Gitea: `<username>`, GitHub: `x-access-token`, GitLab: `oauth2` |
| Work session `git push` / remote ops in `bash` | Acting agent's `AuthorizeActor` account (e.g. `@ouro-bot`) | Same per-platform schema |

- **Repository permissions required:** The forge account assigned to an agent
  (for example `@ouro-bot`) must have **write/push permission** on the
  repository in addition to issue/PR permissions so it can push ticket branches.
- **Process-only secret handling:** Credentials are injected exclusively via
  process environment variables (`GIT_CONFIG_COUNT` / `GIT_CONFIG_KEY_*` /
  `GIT_CONFIG_VALUE_*` configuring an origin-scoped inline credential helper,
  with `GIT_TERMINAL_PROMPT=0`). Tokens are **never** written into
  `.git/config`, embedded in remote URLs, saved under `/workspaces`, or printed
  in logs, shell output, or error messages (shell output and git errors are
  redacted automatically).
- **Fail-closed error reporting:** If `read_account` or the acting agent's
  account is missing/mismatched, or if the forge rejects the token, the Git
  operation fails closed with an error naming the account, base URL, and HTTP
  status (such as `HTTP 401` or `HTTP 403`) — without exposing the token.

### Directory Layout

Under the profile's workspace (`OURO_WORKSPACES/<profile-id>`, or
`<OURO_HOME>-workspaces/<profile-id>` when `OURO_WORKSPACES` is unset):

```text
<OURO_WORKSPACES>/<profile-id>/.ouro-boards/
├── <boardID>/
│   ├── repo/                     # Protected base checkout (auto-cloned & fetched as read_account)
│   └── worktrees/
│       ├── <ticket-1>/           # Isolated git worktree (branch: ouro/ticket-<key> or PR head)
│       └── <ticket-2>/           # Concurrent worktree for another ticket
└── sessions/
    └── worktrees/
        └── <session-id>/         # Isolated worktree for non-board Git work sessions (branch: ouro/session-<short>)
```

- **Auto-clone & fetch (`EnsureRepo`):** If `workspace` is empty on a remote
  board, Ouro clones the repository into `.ouro-boards/<boardID>/repo` (or runs
  `git fetch --prune` if already present) using the board's `read_account`. If
  `workspace` points to an existing local Git repository, Ouro validates it,
  fetches if a remote exists, and protects it as the base checkout.
- **Deterministic per-ticket/PR checkout (`Acquire`):**
  - If the ticket has an open linked PR/MR with a `head_branch`, the worktree
    checks out that branch; otherwise it creates or reuses
    `ouro/ticket-<safeKey>` branched from `origin/HEAD` (or `HEAD`).
  - Concurrent calls for the same `(boardID, ticketKey)` are serialized, while
    different tickets on the same repository execute in parallel in separate
    worktrees.

### Static Write Protection on Base Checkouts

Every base checkout prepared by `worktree.Manager` is registered in
`ProtectedBases()`, which is wired directly into `internal/guard`
(`guard.Guard.ProtectedBases`):

- File and shell tools cannot modify files inside any protected base checkout
  (symlinks and `..` segments are resolved before checking).
- Sandbox policies mount protected base checkouts read-only (`Policy.ReadOnly`).
- Agents can only edit, build, and test inside their assigned worktree.

### Safe Automatic Cleanup & Orphan Detection

Ouro cleans up worktrees automatically once work ends (when a board or
scheduled session completes and changes are pushed, or when an interactive
session switches directories or is deleted) and at the latest during board
sync:

1. Checks `git status --porcelain` for uncommitted changes.
2. Checks `git rev-list` against upstream / remotes for unpushed commits.
3. If the worktree is **clean and pushed**, Ouro runs `git worktree remove`,
   `git worktree prune`, **and deletes the local branch** (`git branch -D`,
   never deleting the base checkout's checked-out branch), then removes the
   entry from `RuntimeStore.Worktrees`.
4. If the worktree has **uncommitted changes** or **unpushed commits**, Ouro
   **never deletes it automatically**. Instead, it preserves the directory and
   marks it in `RuntimeStore.Worktrees` (and on the session) with
   `protected: true` and `protection_reason` (`"uncommitted changes"` or
   `"unpushed commits"`), surfaced visibly in the ticket and session views. It
   can later be inspected manually or removed explicitly with `force: true` via
   `POST /boards/{boardID}/worktrees/{ticketKey}/cleanup`.
5. **Orphaned worktrees:** During each sync, Ouro reconciles aborted/crashed
   active sessions and detects orphaned worktrees belonging to deleted tickets
   or removed boards. Clean/pushed orphans are removed along with their local
   branches; dirty or unpushed orphans are preserved, flagged
   `orphaned` + `protected`, logged, and shown under `ORPHANED WORKTREES` in
   the board overview.
