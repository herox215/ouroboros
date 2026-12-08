// A scripted thread for looking at the page in a browser while it is built
// (pnpm dev). The window itself never uses it: connect picks it only when no
// Wails host is there and the bundle is a dev build.

import type {
  AccessInfo,
  AccessModels,
  AddAccountInput,
  AgentBridge,
  AgentChange,
  AgentInfo,
  AgentJob,
  BoardBridge,
  BoardConfig,
  BoardItem,
  ForgeAccount,
  Lane,
  Link,
  LLMList,
  LoginStep,
  Memory,
  MemoryBridge,
  OptionsBridge,
  ProviderInfo,
  ProviderList,
  SessionBridge,
  SessionInfo,
  SessionTrack,
  TriggerRule,
  WireEvent,
} from './wire';

const wait = (ms: number) => new Promise<void>((resolve) => setTimeout(resolve, ms));

export function demoLink(): Link {
  const handlers: ((batch: WireEvent[]) => void)[] = [];
  const timers = new Set<ReturnType<typeof setTimeout>>();
  let busy = false;
  let scripted = false;
  let question: string | null = null;

  const send = (batch: WireEvent[]) => {
    for (const handler of handlers) handler(batch);
  };
  const later = (ms: number, run: () => void) => {
    const timer = setTimeout(() => {
      timers.delete(timer);
      run();
    }, ms);
    timers.add(timer);
  };
  const stream = (list: WireEvent[], gap = 140) => {
    list.forEach((event, index) => later(index * gap, () => send([event])));
  };
  const stopTimers = () => {
    for (const timer of timers) clearTimeout(timer);
    timers.clear();
  };

  const reply = async (body: string) => {
    send([{ kind: 'say', text: 'Ich sehe mir das an.' }]);
    await wait(220);
    send([{ kind: 'step', tool: 'bash', call_id: 'demo-1', text: 'bash · go test ./…' }]);
    await wait(480);
    send([{ kind: 'step', tool: 'bash', call_id: 'demo-1', text: 'bash · go test ./… · ok', done: true }]);
    for (const word of body.split(/(?= )/)) {
      if (!busy) return;
      send([{ kind: 'answering', text: word }]);
      await wait(12);
    }
    send([{ kind: 'answer', text: body }, { kind: 'working', n: 0 }]);
    busy = false;
  };

  return {
    bridge: {
      async InitialState() {
        return { profile: 'demo', thread: 'thread' };
      },
      async Open() {
        if (!scripted) {
          scripted = true;
          later(500, () => {
            stream([
              { kind: 'working', n: 1 },
              { kind: 'step', tool: 'session_status', call_id: 'demo-0', text: 'session_status · status' },
              { kind: 'step', tool: 'session_status', call_id: 'demo-0', text: 'session_status · status · 2 laufen', done: true },
              { kind: 'say', text: 'Zwei Sessions arbeiten noch: eine prüft die Scroll-Logik, die andere schreibt Tests.' },
              { kind: 'asked', text: 'Soll ich eine davon stoppen?', options: ['Ja, beide stoppen', 'Nein, laufen lassen'], recommended: 'Nein, laufen lassen' },
              { kind: 'working', n: 0 },
            ]);
            question = 'Soll ich eine davon stoppen?';
          });
        }
        return {
          before: 0,
          has_more: false,
          events: [
            { kind: 'message', text: 'Was hängt gerade?', at: new Date(Date.now() - 90000).toISOString() },
            {
              kind: 'answer',
              at: new Date(Date.now() - 85000).toISOString(),
              text: 'Nichts. Ich bin bereit.\n\n## Zuletzt\n\n- `go test ./...` lief durch\n- der Build ist aktuell\n\n```go\nfunc main() {\n\tprintln("bereit")\n}\n```',
            },
          ],
        };
      },
      async History() {
        return { events: [], before: 0, has_more: false };
      },
      async Send(text: string) {
        send([{ kind: 'message', text, at: new Date().toISOString() }, { kind: 'working', n: 1, own: true }]);
        busy = true;
        if (question) {
          question = null;
          send([{ kind: 'asked', text: 'Soll ich eine davon stoppen?', done: true }]);
          await wait(400);
          send([{ kind: 'answer', text: text === 'Ja, beide stoppen' ? 'Beide gestoppt. Der Thread ist wieder frei.' : 'Gut, sie laufen weiter.' }, { kind: 'working', n: 0 }]);
          busy = false;
          return;
        }
        await reply(
          `## Klar\n\nDas ist eine Demo-Antwort auf **${text}**.\n\n- der Verlauf rendert Markdown\n- Werkzeuge erscheinen als schmale Zeilen\n- Antworten wachsen beim Streamen\n\n\`\`\`go\nfunc main() {\n\tprintln("hallo")\n}\n\`\`\`\n\nEin [Link](https://example.com) bleibt Text.`,
        );
      },
      async Stop() {
        busy = false;
        stopTimers();
        send([{ kind: 'canceled', text: 'gestoppt' }, { kind: 'working', n: 0 }]);
      },
    },
    transport: {
      onEvents(handler) {
        handlers.push(handler);
      },
      onEnded() {},
      onRestarting() {},
    },
  };
}

/** A scripted multi-board service for dev preview. */
export function demoBoard(): BoardBridge {
  const before = (minutes: number) => new Date(Date.now() - minutes * 60_000).toISOString();
  const lanes: Lane[] = [
    { id: 'new', name: 'New', order: 0 },
    { id: 'ready', name: 'Ready', order: 1 },
    { id: 'progress', name: 'In Progress', order: 2 },
    { id: 'blocked', name: 'Blocked', order: 3 },
    { id: 'done', name: 'Done', terminal: true, order: 4 },
  ];
  let configs: BoardConfig[] = [
    {
      id: 'local',
      name: 'Local Board',
      source: 'local',
      listen_mentions: true,
      rules: [
        {
          id: 'r1',
          name: 'Triage new items',
          enabled: true,
          event: 'lane_enter',
          lane_id: 'new',
          agent_id: 'agent-3f9a1c07',
          prompt: 'Refine requirements and move to ready.',
        },
      ],
    },
  ];
  const items: BoardItem[] = [
    {
      id: '7',
      key: 'local#7',
      board_id: 'local',
      title: 'Suche über alle Notizen',
      body: 'Die Suche soll auch archivierte Notizen finden.',
      lane_id: 'new',
      created: before(3),
      updated: before(2),
      comments: [{ id: 'c1', author: 'thread', body: 'Initial spec added.', created: before(2) }],
    },
    {
      id: '5',
      key: 'local#5',
      board_id: 'local',
      title: 'Dark Mode für die Einstellungen',
      body: 'Die Einstellungen brauchen einen Dark Mode, der dem System folgt.',
      lane_id: 'progress',
      created: before(180),
      updated: before(25),
      reviews: [{ id: 'pr-1', number: 12, title: 'feat: dark mode', state: 'open', head_branch: 'feat/dark-mode', check_state: 'success' }],
    },
    {
      id: '3',
      key: 'local#3',
      board_id: 'local',
      title: 'Tippfehler im Footer',
      body: 'Im Footer steht „Impresum“.',
      lane_id: 'done',
      created: before(1500),
      updated: before(1400),
    },
  ];
  let accounts: ForgeAccount[] = [];
  return {
    async Boards() {
      return configs.map((config) => ({
        id: config.id,
        name: config.name,
        source: config.source,
        active: items.filter((it) => it.board_id === config.id && it.lane_id !== 'done').length,
        total: items.filter((it) => it.board_id === config.id).length,
        config,
      }));
    },
    async Board(id?: string) {
      const cfg = configs.find((c) => c.id === id) ?? configs[0];
      if (!cfg) throw new Error('board not found');
      return {
        config: cfg,
        lanes,
        items: items.filter((it) => it.board_id === cfg.id),
        last_sync: before(1),
      };
    },
    async Ticket(boardID: string, itemID: string) {
      const item = items.find((it) => it.board_id === boardID && (it.id === itemID || it.key === itemID));
      if (!item) throw new Error(`board item not found: ${boardID}/${itemID}`);
      return item;
    },
    async SaveBoard(cfg: BoardConfig) {
      const idx = configs.findIndex((c) => c.id === cfg.id);
      if (idx >= 0) configs[idx] = cfg;
      else configs = [...configs, cfg];
      return cfg;
    },
    async DeleteBoard(id: string) {
      configs = configs.filter((c) => c.id !== id);
    },
    async SyncBoard() {
      return { lanes, items, changed: false };
    },
    async BoardRules(boardID: string) {
      return configs.find((c) => c.id === boardID)?.rules ?? [];
    },
    async SaveBoardRule(boardID: string, rule: TriggerRule) {
      const cfg = configs.find((c) => c.id === boardID);
      if (!cfg) throw new Error('board not found');
      const rules = [...(cfg.rules ?? [])];
      const idx = rules.findIndex((r) => r.id === rule.id);
      if (idx >= 0) rules[idx] = rule;
      else rules.push(rule);
      cfg.rules = rules;
      return rule;
    },
    async ToggleBoardRule(boardID: string, ruleID: string, enabled: boolean) {
      const cfg = configs.find((c) => c.id === boardID);
      const rule = cfg?.rules?.find((r) => r.id === ruleID);
      if (!rule) throw new Error('rule not found');
      rule.enabled = enabled;
      return rule;
    },
    async DeleteBoardRule(boardID: string, ruleID: string) {
      const cfg = configs.find((c) => c.id === boardID);
      if (cfg?.rules) cfg.rules = cfg.rules.filter((r) => r.id !== ruleID);
    },
    async Accounts() {
      return accounts;
    },
    async AddAccount(input: AddAccountInput) {
      const acc: ForgeAccount = {
        id: `acc-${Date.now().toString(36)}`,
        name: input.name,
        platform: input.platform,
        base_url: input.base_url || 'https://api.github.com',
        username: 'demo-user',
        user_id: '1',
      };
      accounts = [...accounts, acc];
      return acc;
    },
    async RenameAccount(id: string, name: string) {
      const acc = accounts.find((a) => a.id === id);
      if (!acc) throw new Error('account not found');
      acc.name = name;
      return acc;
    },
    async RemoveAccount(id: string) {
      accounts = accounts.filter((a) => a.id !== id);
    },
  };
}

/** A scripted list of sessions to look at beside the scripted board. */
export function demoSessions(): SessionBridge {
  const before = (minutes: number) => new Date(Date.now() - minutes * 60_000).toISOString();
  const list: SessionInfo[] = [
    {
      id: '7be90f3316c4aa81',
      title: 'Dark Mode für die Einstellungen',
      running: true,
      last: before(1),
      board: 'local',
      ticket: 'local#5',
      work: 'Dark Mode für die Einstellungen',
      role: 'implementation',
      since: before(25),
      jobs: [{ n: 1, command: 'go test ./internal/theme/', since: before(3) }],
      agent: 'thread',
    },
    {
      id: '5f1c2a9e4b7d0c12',
      title: 'Suche über alle Notizen',
      running: true,
      last: before(2),
      board: 'local',
      ticket: 'local#7',
      work: 'Suche über alle Notizen',
      role: 'refinement',
      since: before(2),
      agent: 'thread',
    },
    { id: '4c0ffee5a7b8d9e1', title: 'Archive memories', running: false, last: before(380), agent: 'archivist' },
    { id: '91aa0e44c0d1e777', title: 'Tippfehler im Footer', running: false, last: before(1400), agent: 'thread' },
  ];
  const track = (session: SessionInfo): SessionTrack => ({
    ...session,
    events: [
      { kind: 'message', text: 'Bitte den Dark Mode an das System koppeln.', at: before(25) },
      { kind: 'say', text: 'Ich sehe mir `theme.css` an und prüfe, ob es schon `prefers-color-scheme` nutzt.', at: before(24) },
      { kind: 'step', tool: 'read', call_id: 'demo-1', text: 'read · internal/theme/theme.css', done: true, at: before(23) },
      { kind: 'step', tool: 'bash', call_id: 'demo-2', text: 'bash · go test ./internal/theme/', at: before(3) },
    ],
  });
  return {
    async Sessions() {
      return list;
    },
    async Session(id: string) {
      const session = list.find((candidate) => candidate.id === id);
      if (!session) throw new Error(`there is no session ${id} any more`);
      return track(session);
    },
  };
}

/** The scripted agents and their jobs: the agents are renamed in the page
 * alone. */
export function demoAgents(): AgentBridge {
  const after = (minutes: number) => new Date(Date.now() + minutes * 60_000).toISOString();
  let list: AgentInfo[] = [
    { id: 'thread', kind: 'thread', name: 'pythia', soul: 'Ruhig, knapp, mit trockenem Humor.', access: 'claude-1', model: 'opus' },
    { id: 'archivist', kind: 'archivist', name: 'Archivist', reserved: true },
    {
      id: 'agent-3f9a1c07',
      kind: 'custom',
      name: 'Researcher',
      description: 'Digs into sources and compares them before it answers.',
      soul: 'Thorough and sceptical. Names its sources.',
      access: 'openai-1',
      model: 'gpt-5',
    },
  ];
  let made = 0;
  const jobs: AgentJob[] = [
    {
      id: 'a1b2c3d4',
      name: 'Archive memories',
      agent: 'archivist',
      text: 'You are the archivist of the memories this agent keeps of its owner and their environment. You tidy them now, in a scheduled session, while nobody waits for you.',
      cron: '0 4 * * *',
      zone: 'Europe/Berlin',
      next: after(14 * 60),
    },
    {
      id: 'e5f6a7b8',
      name: 'Morgendliche Übersicht',
      agent: 'thread',
      text: 'Sag mir, was heute im Kalender steht und welche Tickets blockiert sind.',
      cron: '30 7 * * 1-5',
      zone: 'Europe/Berlin',
      paused: true,
    },
    {
      id: 'c9d0e1f2',
      name: 'Paper-Recherche',
      agent: 'agent-3f9a1c07',
      text: 'Fasse die neuen Paper zu Agenten-Gedächtnis zusammen.',
      at: after(26 * 60).slice(0, 16),
      zone: 'Europe/Berlin',
      next: after(26 * 60),
    },
  ];
  const free = (id: string, name: string) => {
    if (!name) throw new Error('the name of an agent cannot be empty');
    if (list.some((other) => other.id !== id && other.name.toLowerCase() === name.toLowerCase())) {
      throw new Error(`another agent is called "${name}" already`);
    }
  };
  const of = (change: AgentChange) => ({
    name: change.name.trim(),
    description: change.description.trim() || undefined,
    soul: change.soul.trim() || undefined,
    access: change.access || undefined,
    model: change.model || undefined,
  });
  return {
    async Agents() {
      return list;
    },
    async UpdateAgent(id: string, change: AgentChange) {
      const agent = list.find((candidate) => candidate.id === id);
      if (!agent) throw new Error(`the profile has no agent "${id}"`);
      const next = of(change);
      if (agent.reserved && next.description) throw new Error('what a system agent is for is fixed');
      free(id, next.name);
      const changed = { ...agent, ...next };
      list = list.map((candidate) => (candidate.id === id ? changed : candidate));
      return changed;
    },
    async CreateAgent(change: AgentChange) {
      const next = of(change);
      free('', next.name);
      const agent: AgentInfo = { id: `agent-demo${String(++made).padStart(4, '0')}`, kind: 'custom', ...next };
      list = [...list, agent];
      return agent;
    },
    async DeleteAgent(id: string) {
      const agent = list.find((candidate) => candidate.id === id);
      if (!agent) throw new Error(`the profile has no agent "${id}"`);
      if (agent.kind !== 'custom') throw new Error('a built-in agent cannot be removed');
      list = list.filter((candidate) => candidate.id !== id);
    },
    async AgentModels() {
      await new Promise((resolve) => setTimeout(resolve, 600));
      return [
        { access: 'openai-1', label: 'OpenAI', provider: 'openai', models: ['gpt-5', 'gpt-5-mini', 'o3'] },
        { access: 'claude-1', label: 'Claude Code', provider: 'claude-code', models: ['sonnet', 'opus', 'haiku'] },
        { access: 'deepseek-1', label: 'DeepSeek', provider: 'deepseek', models: [], error: 'it did not answer in time' },
      ];
    },
    async AgentJobs() {
      return jobs;
    },
  };
}

/** The scripted memories: four topics, the core one among them. */
export function demoMemories(): MemoryBridge {
  const ago = (hours: number) => new Date(Date.now() - hours * 3600_000).toISOString();
  const memories: Memory[] = [
    { id: 'm1', topic: 'core', key: 'Sprache', content: 'Der Besitzer schreibt auf Deutsch und möchte Antworten auf Deutsch.', updated: ago(30) },
    { id: 'm2', topic: 'core', key: 'Arbeitsweise', content: 'Knapp antworten.\nErst prüfen, dann behaupten.', updated: ago(5) },
    { id: 'm3', topic: 'general', key: 'Editor', content: 'Nutzt Neovim im Terminal.', updated: ago(70) },
    { id: 'm4', topic: 'heimnetz', key: 'Router', content: 'Fritzbox 7590 unter 192.168.178.1; DHCP-Bereich ab .20.', updated: ago(200) },
    { id: 'm5', topic: 'heimnetz', key: 'NAS', content: 'Läuft unter dem Namen „vault“, Backups nachts um 3 Uhr.', updated: ago(210) },
    { id: 'm6', topic: 'matrix', key: 'Raum', content: 'Der Thread antwortet im Raum „ouro“.', updated: ago(90) },
  ];
  return {
    async Memories() {
      return { memories, total: memories.length + 2, hidden: 2 };
    },
  };
}

/** The options of a scripted node: two accesses, a third provider to sign in
 * with, and a sign-in that asks for a key and is saved. */
export function demoOptions(): OptionsBridge {
  const providers: ProviderInfo[] = [
    { name: 'openai', title: 'OpenAI' },
    { name: 'claude-code', title: 'Claude Code' },
    { name: 'deepseek', title: 'DeepSeek' },
    { name: 'compatible', title: 'OpenAI-compatible API' },
  ];
  let accesses: AccessInfo[] = [
    { id: 'openai-1', provider: 'openai', label: 'OpenAI', about: 'api.openai.com' },
    { id: 'claude-1', provider: 'claude-code', name: 'Work', label: 'Work', about: 'lucas@example.test' },
    { id: 'deepseek-1', provider: 'deepseek', label: 'DeepSeek', about: 'api.deepseek.com' },
  ];
  let llms: LLMList = {
    scopes: [
      { scope: 'owner', access: 'claude-1', model: 'sonnet' },
      { scope: 'sessions', access: 'claude-1', model: 'sonnet' },
      { scope: 'thread', access: 'openai-1', model: 'gpt-5', own: true },
      { scope: 'peers', access: 'claude-1', model: 'sonnet' },
    ],
    fallbacks: [{ access: 'openai-1', model: 'gpt-5-mini' }],
    effort: 'medium',
    efforts: ['', 'low', 'medium', 'high', 'max'],
    efforts_known: true,
  };
  const models: AccessModels[] = [
    { access: 'openai-1', label: 'OpenAI', provider: 'openai', models: ['gpt-5', 'gpt-5-mini', 'o3'] },
    { access: 'claude-1', label: 'Work', provider: 'claude-code', models: ['sonnet', 'opus', 'haiku'] },
    { access: 'deepseek-1', label: 'DeepSeek', provider: 'deepseek', models: [], error: 'it did not answer in time' },
  ];
  const uses = (): ProviderList => {
    const by: Record<string, string[]> = {};
    for (const s of llms.scopes) if (s.scope === 'owner' || s.own) (by[s.access] ??= []).push(s.scope);
    for (const f of llms.fallbacks) if (!(by[f.access] ??= []).includes('fallback')) by[f.access].push('fallback');
    return { providers, accesses: accesses.map((a) => ({ ...a, uses: by[a.id] })) };
  };
  const owner = () => llms.scopes[0];
  let steps: LoginStep[] = [];
  let login = '';
  return {
    async Providers() {
      return uses();
    },
    async LLMs() {
      return llms;
    },
    async SetLLM(scope, access, model) {
      await wait(250);
      llms = {
        ...llms,
        scopes: llms.scopes.map((s) =>
          s.scope === scope
            ? access
              ? { scope, access, model, own: scope !== 'owner' }
              : { scope, access: owner().access, model: owner().model }
            : scope === 'owner' && !s.own
              ? { ...s, access, model }
              : s,
        ),
      };
      return llms;
    },
    async ToggleFallback(access, model) {
      const at = llms.fallbacks.findIndex((f) => f.access === access && f.model === model);
      llms = { ...llms, fallbacks: at >= 0 ? llms.fallbacks.filter((_, i) => i !== at) : [...llms.fallbacks, { access, model }] };
      return llms;
    },
    async SetEffort(effort) {
      llms = { ...llms, effort };
      return llms;
    },
    async RenameAccess(id, name) {
      accesses = accesses.map((a) => (a.id === id ? { ...a, name, label: name || providers.find((p) => p.name === a.provider)!.title } : a));
      return uses();
    },
    async RemoveAccess(id) {
      await wait(400);
      accesses = accesses.filter((a) => a.id !== id);
      return '';
    },
    async StartLogin(provider) {
      login = `login-${Date.now()}`;
      const title = providers.find((p) => p.name === provider)?.title ?? provider;
      steps = [{ kind: 'ask', question: { title: 'API key', text: [`The key of your ${title} account.`], secret: true, hint: 'sk-…' } }];
      return login;
    },
    async LoginStep(id) {
      if (id !== login) throw new Error('the sign-in is over: start it again');
      await wait(400);
      return steps.shift() ?? { kind: 'wait' };
    },
    async AnswerLogin(_id, answer) {
      if (!answer.startsWith('sk-')) {
        steps.push({ kind: 'reject', text: 'API key rejected' }, { kind: 'ask', question: { title: 'API key', secret: true, hint: 'sk-…' } });
        return;
      }
      const access: AccessInfo = { id: `access-${accesses.length + 1}`, provider: 'deepseek', label: 'DeepSeek', about: 'second account' };
      accesses = [...accesses, access];
      steps.push({ kind: 'tell', text: 'Checking the key …' }, { kind: 'done', access, models: ['deepseek-chat', 'deepseek-reasoner'], default: 'deepseek-chat' });
    },
    async CancelLogin() {
      login = '';
    },
    async AgentModels() {
      await wait(500);
      return models;
    },
  };
}
