// What the window receives from the Go side, and what it sends back. The
// shapes mirror internal/plugins/gui/window.go; the kinds are those of
// plugin.SessionEvent, which the window passes on as the terminal UI sees them.

export type Kind =
  | 'message'
  | 'queued'
  | 'unqueued'
  | 'say'
  | 'answering'
  | 'step'
  | 'asked'
  | 'picture'
  | 'answer'
  | 'failed'
  | 'canceled'
  | 'title'
  | 'working';

/** One thing the thread told, as the window shows it. */
export interface WireEvent {
  kind: Kind;
  text?: string;
  tool?: string;
  call_id?: string;
  done?: boolean;
  failed?: boolean;
  at?: string;
  n?: number;
  own?: boolean;
  options?: string[];
  recommended?: string;
}

/** The profile the window belongs to, and the conversation it shows. */
export interface State {
  profile: string;
  thread: string;
}

/** What the thread told so far, when the window opens it. */
export interface Snapshot {
  events: WireEvent[];
  before: number;
  has_more: boolean;
}

/** Supported board provider sources. */
export type BoardSource = 'local' | 'markdown' | 'gitea' | 'github' | 'gitlab';

/** Supported board event kinds for automation rules. */
export type EventKind = 'lane_enter' | 'item_created' | 'review_updated' | 'comment';

/** Linked PR/MR lifecycle state. */
export type ReviewState = 'open' | 'merged' | 'closed';

/** Linked PR/MR aggregated CI check state. */
export type CheckState = 'pending' | 'success' | 'failure' | 'unknown';

/** An automation rule evaluated on board events, see TriggerRule in internal/board. */
export interface TriggerRule {
  id: string;
  name?: string;
  enabled: boolean;
  event: EventKind;
  lane_id?: string;
  agent_id: string;
  prompt: string;
}

/** A configured board, see BoardConfig in internal/board. */
export interface BoardConfig {
  id: string;
  name: string;
  source: BoardSource;
  path?: string;
  base_url?: string;
  repo?: string;
  project?: string;
  read_account?: string;
  workspace?: string;
  lane_labels?: Record<string, string>;
  listen_mentions: boolean;
  rules?: TriggerRule[];
}

/** Navigation summary for a configured board, see BoardSummary in board.go. */
export interface BoardSummary {
  id: string;
  name: string;
  source: BoardSource;
  active: number;
  total: number;
  config: BoardConfig;
}

/** Dynamic column/stage on a board, see Lane in internal/board. */
export interface Lane {
  id: string;
  name: string;
  terminal?: boolean;
  order: number;
}

/** A comment or review note on a board item, see ItemComment in internal/board. */
export interface ItemComment {
  id: string;
  author?: string;
  author_id?: string;
  body: string;
  url?: string;
  created?: string;
  updated?: string;
  is_review?: boolean;
  review_id?: string;
}

/** A linked pull/merge request on a board item, see LinkedReview in internal/board. */
export interface LinkedReview {
  id: string;
  number?: number;
  title: string;
  state: ReviewState;
  head_branch?: string;
  base_branch?: string;
  check_state?: CheckState;
  url?: string;
  updated?: string;
}

/** A ticket/issue on a board, see Item in internal/board. */
export interface BoardItem {
  id: string;
  key: string;
  board_id: string;
  title: string;
  body?: string;
  lane_id: string;
  url?: string;
  author?: string;
  labels?: string[];
  created?: string;
  updated?: string;
  comments?: ItemComment[];
  reviews?: LinkedReview[];
}

/** Alias kept for ticket detail views. */
export type Ticket = BoardItem;

/** Managed git worktree state for a board item, see WorktreeState in internal/board. */
export interface WorktreeState {
  item_id: string;
  path: string;
  branch: string;
  repo_dir?: string;
  created?: string;
  updated?: string;
  protected?: boolean;
  protection_reason?: string;
  orphaned?: boolean;
}

/** Active or warm agent session on a board item, see AgentSession in internal/board. */
export interface AgentSession {
  session_id: string;
  item_id: string;
  agent_id: string;
  last_active?: string;
  summary?: string;
  worktree_path?: string;
  branch?: string;
  worktree_note?: string;
  active?: boolean;
}

/** Unified board snapshot returned by Board(id), see BoardView in internal/board. */
export interface BoardView {
  config: BoardConfig;
  lanes: Lane[];
  items: BoardItem[];
  worktrees?: Record<string, WorktreeState>;
  sessions?: Record<string, AgentSession>;
  last_sync?: string;
}

/** Result of an incremental board sync. */
export interface SyncResult {
  lanes?: Lane[];
  items?: BoardItem[];
  changed?: boolean;
}

/** Supported git-forge platforms for verified accounts. */
export type ForgePlatform = 'gitea' | 'github' | 'gitlab';

/** A verified forge account (non-secret metadata), see accounts.Account. */
export interface ForgeAccount {
  id: string;
  name: string;
  platform: ForgePlatform;
  base_url: string;
  username: string;
  user_id: string;
  display_name?: string;
}

/** Input to verify and add a forge account. */
export interface AddAccountInput {
  name: string;
  platform: ForgePlatform;
  base_url?: string;
  BaseURL?: string;
  token: string;
}

/** The bound methods of the Go window, window.go.gui.Window. */
export interface Bridge {
  InitialState(): Promise<State>;
  Open(): Promise<Snapshot>;
  History(before: number): Promise<Snapshot>;
  Send(text: string): Promise<void>;
  Stop(): Promise<void>;
  /** The build of the page the node serves: a host from before it named one
   * has none, and then the page compares nothing. */
  Assets?(): Promise<string>;
}

/** The bound methods of the Go window for multi-board, rules, and accounts, see board.go. */
export interface BoardBridge {
  Boards(): Promise<BoardSummary[]>;
  Board(id?: string): Promise<BoardView>;
  Ticket(boardID: string, itemID: string): Promise<BoardItem>;
  SaveBoard(cfg: BoardConfig): Promise<BoardConfig>;
  DeleteBoard(id: string): Promise<void>;
  SyncBoard(id: string): Promise<SyncResult>;
  BoardRules(boardID: string): Promise<TriggerRule[]>;
  SaveBoardRule(boardID: string, rule: TriggerRule): Promise<TriggerRule>;
  ToggleBoardRule(boardID: string, ruleID: string, enabled: boolean): Promise<TriggerRule>;
  DeleteBoardRule(boardID: string, ruleID: string): Promise<void>;
  Accounts(): Promise<ForgeAccount[]>;
  AddAccount(input: AddAccountInput): Promise<ForgeAccount>;
  RenameAccount(id: string, name: string): Promise<ForgeAccount>;
  RemoveAccount(id: string): Promise<void>;
}

/** A command that runs in the background for a session, see Job in sessions.go. */
export interface SessionJob {
  n: number;
  command: string;
  since: string;
}

/** A session as the window lists it, see Session in sessions.go. */
export interface SessionInfo {
  id: string;
  title: string;
  /** An answer is on its way in it. */
  running: boolean;
  last: string;
  /** The board item it works on, and its role in it. */
  board?: string;
  ticket?: string;
  work?: string;
  role?: string;
  since?: string;
  jobs?: SessionJob[];
  /** The agent of the profile it runs as, see AgentInfo: a host from before
   * agents names none. */
  agent?: string;
}

/** One session in full: its line of the list and what it told lately. */
export interface SessionTrack extends SessionInfo {
  events: WireEvent[];
}

/** The bound methods of the Go window that show the sessions, see sessions.go. */
export interface SessionBridge {
  Sessions(): Promise<SessionInfo[]>;
  Session(id: string): Promise<SessionTrack>;
}

/** An agent of the profile, see Agent in agents.go. The agent of the thread is
 * called as the profile is. */
export interface AgentInfo {
  id: string;
  /** What the agent is: 'thread' for the agent of the thread, 'archivist' for
   * the built-in archivist, 'custom' for one the owner made. */
  kind: string;
  name: string;
  /** What the agent is for and who it is, as the owner wrote them: none for
   * nothing. */
  description?: string;
  soul?: string;
  /** The model of its own the agent answers with, through that access of the
   * node: none for the model of the settings, which the agent of the thread
   * always answers with. */
  access?: string;
  model?: string;
  /** The effort of its own the agent answers with: none for the effort of the
   * settings, which the agent of the thread always answers with. */
  effort?: string;
  /** Assigned forge platform account IDs. */
  accounts?: string[];
  /** The agent is kept for the work of the system: the archivist. What it is
   * for is fixed, and no agent hands it a task. */
  reserved?: boolean;
}

/** What the owner says of an agent, see AgentChange in agents.go. */
export interface AgentChange {
  name: string;
  description: string;
  soul: string;
  /** Both '' for the model of the settings. */
  access: string;
  model: string;
  /** '' for the effort of the settings; the agent of the thread takes none. */
  effort: string;
  /** Optional forge account IDs assigned to this agent. */
  accounts?: string[];
}

/** The models of an access of the node an agent may answer with, see
 * AccessModels in agents.go: error says why it did not list them now. */
export interface AccessModels {
  access: string;
  label: string;
  provider: string;
  models: string[];
  error?: string;
}

/** A scheduled job, see AgentJob in jobs.go: what is planned, not what came
 * of it. */
export interface AgentJob {
  id: string;
  name: string;
  /** The ID of the agent it runs as. */
  agent: string;
  text?: string;
  cron?: string;
  at?: string;
  zone?: string;
  next?: string;
  paused?: boolean;
}

/** The bound methods of the Go window that show and change the agents and
 * list the scheduled jobs, see agents.go and jobs.go. */
export interface AgentBridge {
  Agents(): Promise<AgentInfo[]>;
  UpdateAgent(id: string, change: AgentChange): Promise<AgentInfo>;
  CreateAgent(change: AgentChange): Promise<AgentInfo>;
  DeleteAgent(id: string): Promise<void>;
  AgentModels(): Promise<AccessModels[]>;
  AgentJobs(): Promise<AgentJob[]>;
}

/** A memory the agent of the owner collected, see Memory in memories.go. */
export interface Memory {
  id: string;
  topic: string;
  key: string;
  content: string;
  /** When it was changed last, in RFC 3339. */
  updated: string;
  /** When a memory of a state ends; none for never. */
  expires?: string;
}

/** The memories that have not expired, the latest updated first, and the
 * counts beyond them, see MemoryList in memories.go. */
export interface MemoryList {
  memories: Memory[];
  /** How many memories there are, those expired included. */
  total: number;
  /** How many expired memories are left out. */
  hidden: number;
}

/** The bound method of the Go window that lists the memories, see
 * memories.go. */
export interface MemoryBridge {
  Memories(): Promise<MemoryList>;
}

/** A provider of this ouro to sign in with, see ProviderInfo in providers.go. */
export interface ProviderInfo {
  name: string;
  title: string;
}

/** An access of the node, see AccessInfo in providers.go. What it signs in
 * with is never part of it. */
export interface AccessInfo {
  id: string;
  provider: string;
  /** What the owner calls it, none for nothing; label is what it is shown as,
   * about what tells it apart, like the account. */
  name?: string;
  label: string;
  about?: string;
  /** Its provider is not part of this ouro: its plugin is turned off. */
  missing?: boolean;
  /** The scopes that answer through it, see Scope, and 'fallback'. */
  uses?: string[];
}

/** The providers and the accesses of the node, see ProviderList. */
export interface ProviderList {
  providers: ProviderInfo[];
  accesses: AccessInfo[];
}

/** The scopes of the node: the owner, which the others follow until they have
 * a model of their own, the thread, the sessions and peers. */
export type Scope = 'owner' | 'thread' | 'sessions' | 'peers';

/** What one scope answers with, see ScopeLLM: own says that the owner chose it
 * for the scope; else it is what the owner is answered with. */
export interface ScopeLLM {
  scope: Scope;
  access: string;
  model: string;
  own?: boolean;
}

/** What the scopes of the node answer with, see LLMList in providers.go. */
export interface LLMList {
  scopes: ScopeLLM[];
  fallbacks: { access: string; model: string }[];
  /** How much the model thinks before it answers the owner: '' for what the
   * model does by itself. */
  effort: string;
  efforts: string[];
  /** models.dev lists the model, and efforts are those it takes. */
  efforts_known?: boolean;
}

/** What a provider asks while it signs in, see LoginQuestion. A secret it has
 * is never sent: known says that an empty answer keeps it. */
export interface LoginQuestion {
  title: string;
  text?: string[];
  default?: string;
  hint?: string;
  secret?: boolean;
  known?: boolean;
}

/** What a sign-in wants of the page, see LoginStep in providers.go. */
export interface LoginStep {
  kind: 'ask' | 'tell' | 'reject' | 'open' | 'done' | 'failed' | 'wait';
  question?: LoginQuestion;
  text?: string;
  access?: AccessInfo;
  models?: string[];
  default?: string;
}

/** The bound methods of the Go window behind the options of the node, see
 * providers.go; AgentModels lists the models of every access. */
export interface OptionsBridge {
  Providers(): Promise<ProviderList>;
  LLMs(): Promise<LLMList>;
  SetLLM(scope: Scope, access: string, model: string): Promise<LLMList>;
  ToggleFallback(access: string, model: string): Promise<LLMList>;
  SetEffort(effort: string): Promise<LLMList>;
  RenameAccess(id: string, name: string): Promise<ProviderList>;
  RemoveAccess(id: string): Promise<string>;
  StartLogin(provider: string, again: string): Promise<string>;
  LoginStep(id: string): Promise<LoginStep>;
  AnswerLogin(id: string, answer: string): Promise<void>;
  CancelLogin(id: string): Promise<void>;
  AgentModels(): Promise<AccessModels[]>;
}

/** A field of the form a gateway asks for, see GatewayFieldInfo in gateways.go.
 * The value of a secret is always empty. */
export interface GatewayField {
  key: string;
  label?: string;
  kind: 'text' | 'secret' | 'list' | 'bool' | string;
  value?: string;
  list?: string[];
  on?: boolean;
  /** A public text under the field, never a value. */
  hint?: string;
}

/** A gateway of the profile, see GatewayInfo: never a password or a token. */
export interface GatewayInfo {
  name: string;
  title: string;
  enabled: boolean;
  homeserver?: string;
  user_id?: string;
  allowed_users: string[];
  logged_in: boolean;
  status?: string;
  fields?: GatewayField[];
}

/** What the owner changes of a gateway, see GatewayChangeBody. An empty
 * password keeps the login the gateway has. */
export interface GatewayChange {
  enabled: boolean;
  homeserver?: string;
  user_id?: string;
  password?: string;
  allowed_users?: string[];
  logout?: boolean;
  values?: Record<string, string>;
  lists?: Record<string, string[]>;
}

/** The bound methods of the Go window behind the gateways, see gateways.go. */
export interface GatewayBridge {
  Gateways(): Promise<GatewayInfo[]>;
  SaveGateway(name: string, change: GatewayChange): Promise<GatewayInfo[]>;
}

/** What the window is told while it watches: what the thread tells, and that
 * the stream ended or the process starts anew. */
export interface Transport {
  onEvents(handler: (events: WireEvent[]) => void): void;
  onEnded(handler: () => void): void;
  onRestarting(handler: () => void): void;
}

export interface Link {
  bridge: Bridge;
  transport: Transport;
  /** Loads the page anew, as the window does when the node serves another
   * build: a test hands in what happens instead of a navigation. */
  reload?(): void;
}

/** All the page talks through: the thread, and the board, the sessions and the
 * agents beside it. */
export interface Host extends Link {
  board: BoardBridge;
  sessions: SessionBridge;
  agents: AgentBridge;
  memories: MemoryBridge;
  /** The options of the node: a host from before them has none. */
  options?: OptionsBridge;
  /** The gateways of the profile: a host from before them has none. */
  gateways?: GatewayBridge;
}
