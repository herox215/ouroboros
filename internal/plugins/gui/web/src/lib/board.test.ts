import { afterEach, describe, expect, it, vi } from 'vitest';
import { Board } from './board.svelte';
import type {
  AddAccountInput,
  BoardBridge,
  BoardConfig,
  BoardItem,
  BoardSummary,
  BoardView,
  ForgeAccount,
  Lane,
  TriggerRule,
} from './wire';

const LANES: Lane[] = [
  { id: 'new', name: 'New', order: 0 },
  { id: 'ready', name: 'Ready', order: 1 },
  { id: 'progress', name: 'In Progress', order: 2 },
  { id: 'blocked', name: 'Blocked', order: 3 },
  { id: 'done', name: 'Done', terminal: true, order: 4 },
];

const LOCAL_CONFIG: BoardConfig = {
  id: 'local',
  name: 'Local Board',
  source: 'local',
  listen_mentions: true,
};

const REMOTE_CONFIG: BoardConfig = {
  id: 'gitea-app',
  name: 'App Repo',
  source: 'gitea',
  base_url: 'https://git.example.com',
  repo: 'team/app',
  read_account: 'acc-1',
  listen_mentions: true,
};

const summary = (config: BoardConfig = LOCAL_CONFIG, active = 1, total = 2): BoardSummary => ({
  id: config.id,
  name: config.name,
  source: config.source,
  active,
  total,
  config,
});

const view = (config: BoardConfig = LOCAL_CONFIG, lastSync = '2026-11-16T09:05:00Z'): BoardView => ({
  config,
  lanes: LANES,
  items: [
    {
      id: '2',
      key: `${config.id}#2`,
      board_id: config.id,
      title: 'Export',
      lane_id: 'new',
      created: '2026-11-16T09:00:00Z',
      updated: '2026-11-16T09:00:00Z',
    },
    {
      id: '1',
      key: `${config.id}#1`,
      board_id: config.id,
      title: 'Typo',
      lane_id: 'done',
      created: '2026-11-16T08:00:00Z',
      updated: '2026-11-16T08:00:00Z',
    },
  ],
  last_sync: lastSync,
});

const ticket = (id: string, title = 'Export', boardID = 'local'): BoardItem => ({
  id,
  key: `${boardID}#${id}`,
  board_id: boardID,
  title,
  body: 'as CSV',
  lane_id: 'new',
  created: '2026-11-16T09:00:00Z',
  updated: '2026-11-16T09:00:00Z',
});

/** A promise the test settles when it wants to. */
function deferred<T>() {
  let resolve!: (value: T) => void;
  let reject!: (error: unknown) => void;
  const promise = new Promise<T>((res, rej) => {
    resolve = res;
    reject = rej;
  });
  return { promise, resolve, reject };
}

function bridge(over: Partial<BoardBridge> = {}): BoardBridge & {
  boards: number;
  tickets: [string, string][];
  synced: string[];
} {
  const calls = {
    boards: 0,
    tickets: [] as [string, string][],
    synced: [] as string[],
  };
  let configs: BoardConfig[] = [LOCAL_CONFIG];
  let rulesByBoard: Record<string, TriggerRule[]> = { local: [] };
  let accounts: ForgeAccount[] = [];
  return Object.assign(calls, {
    Boards: async () => configs.map((cfg) => summary(cfg)),
    Board: async (id?: string) => {
      calls.boards++;
      const cfg = configs.find((c) => c.id === id) ?? configs[0];
      return view(cfg);
    },
    Ticket: async (boardID: string, itemID: string) => {
      calls.tickets.push([boardID, itemID]);
      return ticket(itemID, 'Export', boardID);
    },
    SaveBoard: async (cfg: BoardConfig) => {
      const idx = configs.findIndex((c) => c.id === cfg.id);
      if (idx >= 0) configs[idx] = cfg;
      else configs = [...configs, cfg];
      return cfg;
    },
    DeleteBoard: async (id: string) => {
      configs = configs.filter((c) => c.id !== id);
    },
    SyncBoard: async (id: string) => {
      calls.synced.push(id);
      return { lanes: LANES, items: view().items, changed: true };
    },
    BoardRules: async (boardID: string) => rulesByBoard[boardID] ?? [],
    SaveBoardRule: async (boardID: string, rule: TriggerRule) => {
      const list = [...(rulesByBoard[boardID] ?? [])];
      const idx = list.findIndex((r) => r.id === rule.id);
      if (idx >= 0) list[idx] = rule;
      else list.push(rule);
      rulesByBoard = { ...rulesByBoard, [boardID]: list };
      return rule;
    },
    ToggleBoardRule: async (boardID: string, ruleID: string, enabled: boolean) => {
      const list = (rulesByBoard[boardID] ?? []).map((r) => (r.id === ruleID ? { ...r, enabled } : r));
      rulesByBoard = { ...rulesByBoard, [boardID]: list };
      return list.find((r) => r.id === ruleID)!;
    },
    DeleteBoardRule: async (boardID: string, ruleID: string) => {
      rulesByBoard = { ...rulesByBoard, [boardID]: (rulesByBoard[boardID] ?? []).filter((r) => r.id !== ruleID) };
    },
    Accounts: async () => accounts,
    AddAccount: async (input: AddAccountInput) => {
      const acc: ForgeAccount = {
        id: `acc-${accounts.length + 1}`,
        name: input.name,
        platform: input.platform,
        base_url: input.base_url || 'https://api.github.com',
        username: 'alice',
        user_id: '42',
      };
      accounts = [...accounts, acc];
      return acc;
    },
    RenameAccount: async (id: string, name: string) => {
      accounts = accounts.map((a) => (a.id === id ? { ...a, name } : a));
      return accounts.find((a) => a.id === id)!;
    },
    RemoveAccount: async (id: string) => {
      accounts = accounts.filter((a) => a.id !== id);
    },
    ...over,
  });
}

describe('Board', () => {
  afterEach(() => vi.useRealTimers());

  it('reads the board when it starts, and again every few seconds until it stops', async () => {
    vi.useFakeTimers();
    const b = bridge();
    const board = new Board(b, 1000);
    expect(board.view).toBeNull();
    board.start();
    board.start(); // it reads already
    await vi.advanceTimersByTimeAsync(0);
    expect(b.boards).toBe(1);
    expect(board.selected).toBe('local');
    expect(board.view?.items).toHaveLength(2);
    await vi.advanceTimersByTimeAsync(2000);
    expect(b.boards).toBe(3);
    board.stop();
    board.stop(); // nothing to stop
    await vi.advanceTimersByTimeAsync(5000);
    expect(b.boards).toBe(3);
    expect(board.view).not.toBeNull();
    board.start();
    await vi.advanceTimersByTimeAsync(0);
    expect(b.boards).toBe(4);
    board.stop();
  });

  it('keeps what it showed while the board cannot be read, and says why', async () => {
    let fail = false;
    const b = bridge({
      Board: async () => {
        if (fail) throw new Error('the board cannot be read');
        return view(LOCAL_CONFIG, '2026-11-16T09:10:00Z');
      },
    });
    const board = new Board(b);
    await board.refresh();
    expect(board.error).toBe('');
    expect(board.view?.last_sync).toBe('2026-11-16T09:10:00Z');
    fail = true;
    await board.refresh();
    expect(board.error).toBe('the board cannot be read');
    expect(board.view?.last_sync).toBe('2026-11-16T09:10:00Z');
    fail = false;
    await board.refresh();
    expect(board.error).toBe('');
  });

  it('says what went wrong when that is no error', async () => {
    const board = new Board(
      bridge({
        Board: () => Promise.reject('no board here'),
      }),
    );
    await board.refresh();
    expect(board.error).toBe('no board here');
  });

  it('sets its clock with every reading', async () => {
    vi.useFakeTimers();
    vi.setSystemTime(new Date('2026-11-16T12:00:00Z'));
    const board = new Board(bridge());
    vi.setSystemTime(new Date('2026-11-16T12:05:00Z'));
    await board.refresh();
    expect(board.now).toBe(Date.parse('2026-11-16T12:05:00Z'));
  });

  it('opens a ticket, reads it again with the board, and closes it', async () => {
    const b = bridge();
    const board = new Board(b);
    await board.refresh();
    await board.open('2');
    expect(board.opened).toBe('2');
    expect(board.ticket?.id).toBe('2');
    expect(b.tickets).toEqual([['local', '2']]);
    await board.refresh();
    expect(b.tickets).toEqual([
      ['local', '2'],
      ['local', '2'],
    ]);
    board.close();
    expect(board.opened).toBeNull();
    expect(board.ticket).toBeNull();
    await board.refresh();
    expect(b.tickets).toEqual([
      ['local', '2'],
      ['local', '2'],
    ]);
  });

  it('shows no ticket of another while the one opened is on its way', async () => {
    const second = deferred<BoardItem>();
    const b = bridge({
      Ticket: (_boardID: string, id: string) => (id === '1' ? second.promise : Promise.resolve(ticket(id))),
    });
    const board = new Board(b);
    await board.refresh();
    await board.open('2');
    const opening = board.open('1');
    expect(board.opened).toBe('1');
    expect(board.ticket).toBeNull();
    second.resolve(ticket('1', 'Typo'));
    await opening;
    expect(board.ticket?.title).toBe('Typo');
  });

  it('keeps the ticket it shows while it is read again', async () => {
    const again = deferred<BoardItem>();
    let reads = 0;
    const board = new Board(
      bridge({
        Ticket: (_boardID: string, id: string) => (++reads === 1 ? Promise.resolve(ticket(id)) : again.promise),
      }),
    );
    await board.refresh();
    await board.open('2');
    const reading = board.open('2');
    expect(board.ticket?.id).toBe('2');
    again.resolve(ticket('2', 'Export, renamed'));
    await reading;
    expect(board.ticket?.title).toBe('Export, renamed');
  });

  it('drops the answer for a ticket that was left meanwhile', async () => {
    const slow = deferred<BoardItem>();
    const failing = deferred<BoardItem>();
    const b = bridge({
      Ticket: (_boardID: string, id: string) =>
        id === '1' ? slow.promise : id === '3' ? failing.promise : Promise.resolve(ticket(id)),
    });
    const board = new Board(b);
    await board.refresh();
    const first = board.open('1');
    await board.open('2');
    slow.resolve(ticket('1', 'Typo'));
    await first;
    expect(board.opened).toBe('2');
    expect(board.ticket?.id).toBe('2');
    // The same holds for one that fails, and for one that was closed.
    const third = board.open('3');
    board.close();
    failing.reject(new Error('gone'));
    await third;
    expect(board.ticketError).toBe('');
    expect(board.opened).toBeNull();
    const fourth = deferred<BoardItem>();
    const late = new Board(bridge({ Ticket: () => fourth.promise }));
    await late.refresh();
    const opening = late.open('4');
    late.close();
    fourth.resolve(ticket('4'));
    await opening;
    expect(late.ticket).toBeNull();
  });

  it('says why a ticket cannot be read, and forgets that once it can', async () => {
    let gone = true;
    const board = new Board(
      bridge({
        Ticket: async (_boardID: string, id: string) => {
          if (gone) throw new Error('the board has no ticket 9 any more');
          return ticket(id);
        },
      }),
    );
    await board.refresh();
    await board.open('9');
    expect(board.ticket).toBeNull();
    expect(board.ticketError).toBe('the board has no ticket 9 any more');
    gone = false;
    await board.refresh();
    expect(board.ticketError).toBe('');
    expect(board.ticket?.id).toBe('9');
    // Another ticket starts without the error of the one before.
    gone = true;
    await board.open('9');
    expect(board.ticketError).not.toBe('');
    const other = board.open('8');
    expect(board.ticketError).toBe('');
    await other;
  });

  it('switches between multiple boards, saves/deletes boards, and manages rules and accounts', async () => {
    const b = bridge();
    const board = new Board(b);
    await board.refresh();
    expect(board.boards.map((s) => s.id)).toEqual(['local']);

    const saved = await board.saveBoard(REMOTE_CONFIG);
    expect(saved?.id).toBe('gitea-app');
    expect(board.selected).toBe('gitea-app');
    expect(board.boards.map((s) => s.id)).toEqual(['local', 'gitea-app']);

    await board.open('2');
    expect(board.opened).toBe('2');
    board.select('local');
    expect(board.selected).toBe('local');
    expect(board.opened).toBeNull();
    await board.refresh();

    await board.sync('local');
    expect(b.synced).toEqual(['local']);

    const rule: TriggerRule = {
      id: 'r1',
      name: 'Auto triage',
      enabled: true,
      event: 'lane_enter',
      lane_id: 'new',
      agent_id: 'thread',
      prompt: 'Triage new ticket.',
    };
    await board.saveRule('local', rule);
    expect(board.rules).toHaveLength(1);
    await board.toggleRule('local', 'r1', false);
    expect(board.rules[0].enabled).toBe(false);
    await board.deleteRule('local', 'r1');
    expect(board.rules).toHaveLength(0);

    const acc = await board.addAccount({
      name: 'Work Gitea',
      platform: 'gitea',
      base_url: 'https://git.example.com',
      token: 'secret-token',
    });
    expect(acc?.username).toBe('alice');
    expect(board.accounts).toHaveLength(1);
    await board.renameAccount(acc!.id, 'Team Gitea');
    expect(board.accounts[0].name).toBe('Team Gitea');
    await board.removeAccount(acc!.id);
    expect(board.accounts).toHaveLength(0);

    await board.deleteBoard('gitea-app');
    expect(board.boards.map((s) => s.id)).toEqual(['local']);
  });
});
