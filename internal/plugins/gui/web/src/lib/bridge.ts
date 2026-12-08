import type {
  AccessModels,
  AddAccountInput,
  AgentBridge,
  AgentChange,
  AgentInfo,
  AgentJob,
  BoardBridge,
  BoardConfig,
  BoardItem,
  BoardSummary,
  BoardView,
  Bridge,
  ForgeAccount,
  GatewayBridge,
  GatewayChange,
  GatewayInfo,
  Host,
  LLMList,
  LoginStep,
  MemoryBridge,
  MemoryList,
  OptionsBridge,
  ProviderList,
  Scope,
  SessionBridge,
  SessionInfo,
  SessionTrack,
  Snapshot,
  State,
  SyncResult,
  Transport,
  TriggerRule,
  WireEvent,
} from './wire';

/** The part of the Wails runtime the window uses. */
interface Runtime {
  EventsOn(name: string, handler: (...data: unknown[]) => void): () => void;
}

/** The bindings Wails generates from the exported methods of Window. */
interface WindowBindings {
  InitialState(): Promise<State>;
  Open(): Promise<Snapshot>;
  History(before: number): Promise<Snapshot>;
  Send(text: string): Promise<void>;
  Stop(): Promise<void>;
  /** Multi-board, trigger rules, and forge accounts, see board.go. */
  Boards?(): Promise<BoardSummary[]>;
  Board?(id?: string): Promise<BoardView>;
  Ticket?(boardID: string, itemID: string): Promise<BoardItem>;
  SaveBoard?(cfg: BoardConfig): Promise<BoardConfig>;
  DeleteBoard?(id: string): Promise<void>;
  SyncBoard?(id: string): Promise<SyncResult>;
  BoardRules?(boardID: string): Promise<TriggerRule[]>;
  SaveBoardRule?(boardID: string, rule: TriggerRule): Promise<TriggerRule>;
  ToggleBoardRule?(boardID: string, ruleID: string, enabled: boolean): Promise<TriggerRule>;
  DeleteBoardRule?(boardID: string, ruleID: string): Promise<void>;
  Accounts?(): Promise<ForgeAccount[]>;
  AddAccount?(input: AddAccountInput): Promise<ForgeAccount>;
  RenameAccount?(id: string, name: string): Promise<ForgeAccount>;
  RemoveAccount?(id: string): Promise<void>;
  /** The sessions: a host from before it had them has neither. */
  Sessions?(): Promise<SessionInfo[]>;
  Session?(id: string): Promise<SessionTrack>;
  /** The agents: a host from before it had them has neither. */
  Agents?(): Promise<AgentInfo[]>;
  UpdateAgent?(id: string, change: AgentChange): Promise<AgentInfo>;
  CreateAgent?(change: AgentChange): Promise<AgentInfo>;
  DeleteAgent?(id: string): Promise<void>;
  AgentModels?(): Promise<AccessModels[]>;
  /** The scheduled jobs: a host from before them has none. */
  AgentJobs?(): Promise<AgentJob[]>;
  /** The memories: a host from before them has none. */
  Memories?(): Promise<MemoryList>;
  /** The options of the node, see providers.go: a host from before them has
   * none of them. */
  Providers?(): Promise<ProviderList>;
  LLMs?(): Promise<LLMList>;
  SetLLM?(scope: Scope, access: string, model: string): Promise<LLMList>;
  ToggleFallback?(access: string, model: string): Promise<LLMList>;
  SetEffort?(effort: string): Promise<LLMList>;
  RenameAccess?(id: string, name: string): Promise<ProviderList>;
  RemoveAccess?(id: string): Promise<string>;
  StartLogin?(provider: string, again: string): Promise<string>;
  LoginStep?(id: string): Promise<LoginStep>;
  AnswerLogin?(id: string, answer: string): Promise<void>;
  CancelLogin?(id: string): Promise<void>;
  /** The gateways of the profile, see gateways.go: a host from before them
   * has none. */
  Gateways?(): Promise<GatewayInfo[]>;
  SaveGateway?(name: string, change: GatewayChange): Promise<GatewayInfo[]>;
  /** The build of the page, see window.go: a host from before it named one
   * has none. */
  Assets?(): string;
}

/** What a host that has no board answers when it is asked for one. */
const noBoard = () => Promise.reject(new Error('this ouro has no board'));

/** What a host that has no sessions answers when it is asked for one. */
const noSessions = () => Promise.reject(new Error('this ouro has no sessions'));

/** What a host that has no agents answers when it is asked for one. */
const noAgents = () => Promise.reject(new Error('this ouro lists no agents'));

/** What a host that lists no jobs of its agents answers when it is asked. */
const noJobs = () => Promise.reject(new Error('this ouro lists no jobs'));

/** What a host that lists no memories answers when it is asked. */
const noMemories = () => Promise.reject(new Error('this ouro lists no memories'));

/** What a host without the options of the node answers when it is asked. */
const noOptions = () => Promise.reject(new Error('this ouro has no options of the node'));

/** The options of the node, for a host that has them: one that has none
 * shows the options of the window alone. */
function optionsOf(bindings: WindowBindings): OptionsBridge | undefined {
  if (!bindings.Providers || !bindings.LLMs) return undefined;
  return {
    Providers: () => bindings.Providers?.() ?? noOptions(),
    LLMs: () => bindings.LLMs?.() ?? noOptions(),
    SetLLM: (scope, access, model) => bindings.SetLLM?.(scope, access, model) ?? noOptions(),
    ToggleFallback: (access, model) => bindings.ToggleFallback?.(access, model) ?? noOptions(),
    SetEffort: (effort) => bindings.SetEffort?.(effort) ?? noOptions(),
    RenameAccess: (id, name) => bindings.RenameAccess?.(id, name) ?? noOptions(),
    RemoveAccess: (id) => bindings.RemoveAccess?.(id) ?? noOptions(),
    StartLogin: (provider, again) => bindings.StartLogin?.(provider, again) ?? noOptions(),
    LoginStep: (id) => bindings.LoginStep?.(id) ?? noOptions(),
    AnswerLogin: (id, answer) => bindings.AnswerLogin?.(id, answer) ?? noOptions(),
    CancelLogin: (id) => bindings.CancelLogin?.(id) ?? noOptions(),
    AgentModels: () => bindings.AgentModels?.() ?? noOptions(),
  };
}

/** The gateways, for a host that has them. */
function gatewaysOf(bindings: WindowBindings): GatewayBridge | undefined {
  if (!bindings.Gateways || !bindings.SaveGateway) return undefined;
  return {
    Gateways: () => bindings.Gateways?.() ?? noOptions(),
    SaveGateway: (name, change) => bindings.SaveGateway?.(name, change) ?? noOptions(),
  };
}

interface Globals {
  go?: { gui?: { Window?: WindowBindings } };
  runtime?: Runtime;
}

/** The window Wails hosts. */
function wailsHost(): Host | null {
  const host = globalThis as unknown as Globals;
  const bindings = host.go?.gui?.Window;
  const runtime = host.runtime;
  if (!bindings || !runtime) return null;
  const bridge: Bridge = {
    InitialState: () => bindings.InitialState(),
    Open: () => bindings.Open(),
    History: (before) => bindings.History(before),
    Send: (text) => bindings.Send(text),
    Stop: () => bindings.Stop(),
    Assets: () => Promise.resolve(bindings.Assets?.() ?? ''),
  };
  const board: BoardBridge = {
    Boards: () => bindings.Boards?.() ?? noBoard(),
    Board: (id?: string) => bindings.Board?.(id ?? '') ?? noBoard(),
    Ticket: (boardID: string, itemID: string) => bindings.Ticket?.(boardID, itemID) ?? noBoard(),
    SaveBoard: (cfg: BoardConfig) => bindings.SaveBoard?.(cfg) ?? noBoard(),
    DeleteBoard: (id: string) => bindings.DeleteBoard?.(id) ?? noBoard(),
    SyncBoard: (id: string) => bindings.SyncBoard?.(id) ?? noBoard(),
    BoardRules: (boardID: string) => bindings.BoardRules?.(boardID) ?? noBoard(),
    SaveBoardRule: (boardID: string, rule: TriggerRule) => bindings.SaveBoardRule?.(boardID, rule) ?? noBoard(),
    ToggleBoardRule: (boardID: string, ruleID: string, enabled: boolean) => bindings.ToggleBoardRule?.(boardID, ruleID, enabled) ?? noBoard(),
    DeleteBoardRule: (boardID: string, ruleID: string) => bindings.DeleteBoardRule?.(boardID, ruleID) ?? noBoard(),
    Accounts: () => bindings.Accounts?.() ?? noBoard(),
    AddAccount: (input: AddAccountInput) => bindings.AddAccount?.(input) ?? noBoard(),
    RenameAccount: (id: string, name: string) => bindings.RenameAccount?.(id, name) ?? noBoard(),
    RemoveAccount: (id: string) => bindings.RemoveAccount?.(id) ?? noBoard(),
  };
  const sessions: SessionBridge = {
    Sessions: () => bindings.Sessions?.() ?? noSessions(),
    Session: (id) => bindings.Session?.(id) ?? noSessions(),
  };
  const agents: AgentBridge = {
    Agents: () => bindings.Agents?.() ?? noAgents(),
    UpdateAgent: (id, change) => bindings.UpdateAgent?.(id, change) ?? noAgents(),
    CreateAgent: (change) => bindings.CreateAgent?.(change) ?? noAgents(),
    DeleteAgent: (id) => bindings.DeleteAgent?.(id) ?? noAgents(),
    AgentModels: () => bindings.AgentModels?.() ?? noAgents(),
    AgentJobs: () => bindings.AgentJobs?.() ?? noJobs(),
  };
  const memories: MemoryBridge = {
    Memories: () => bindings.Memories?.() ?? noMemories(),
  };
  const transport: Transport = {
    onEvents(handler) {
      runtime.EventsOn('ouro:events', (batch) => {
        if (Array.isArray(batch)) handler(batch as WireEvent[]);
      });
    },
    onEnded(handler) {
      runtime.EventsOn('ouro:ended', () => handler());
    },
    onRestarting(handler) {
      runtime.EventsOn('ouro:restarting', () => handler());
    },
  };
  return { bridge, transport, board, sessions, agents, memories, options: optionsOf(bindings), gateways: gatewaysOf(bindings) };
}

/** What the page talks through: the native window, or none when the page is
 * looked at outside of it (a scratch page mounts the scripted thread). */
export function connect(): Host | null {
  return wailsHost();
}
