import { afterEach, expect, it, vi } from 'vitest';
import { connect } from './bridge';

afterEach(() => vi.unstubAllGlobals());
it('maps numeric History cursors to the native Window binding without converting them', async () => {
  const snapshot = { events: [], before: 12, has_more: true };
  const History = vi.fn(async (_before: number) => snapshot);
  vi.stubGlobal('go', { gui: { Window: { History } } });
  vi.stubGlobal('runtime', { EventsOn: vi.fn() });
  expect(await connect()!.bridge.History(345)).toBe(snapshot);
  expect(History).toHaveBeenCalledExactlyOnceWith(345);
});

it('reads the board through the native Window binding', async () => {
  const board = { config: { id: 'local', name: 'Local', source: 'local', listen_mentions: true }, lanes: [], items: [] };
  const ticket = { id: '7', key: 'local#7', board_id: 'local', title: 'T', lane_id: 'new' };
  const Board = vi.fn(async (_id?: string) => board);
  const Ticket = vi.fn(async (_boardID: string, _itemID: string) => ticket);
  vi.stubGlobal('go', { gui: { Window: { Board, Ticket } } });
  vi.stubGlobal('runtime', { EventsOn: vi.fn() });
  const host = connect()!;
  expect(await host.board.Board('local')).toBe(board);
  expect(await host.board.Ticket('local', '7')).toBe(ticket);
  expect(Ticket).toHaveBeenCalledExactlyOnceWith('local', '7');
});

it('says that a window from before the board has none', async () => {
  vi.stubGlobal('go', { gui: { Window: {} } });
  vi.stubGlobal('runtime', { EventsOn: vi.fn() });
  const host = connect()!;
  await expect(host.board.Board('local')).rejects.toThrow('this ouro has no board');
  await expect(host.board.Ticket('local', '1')).rejects.toThrow('this ouro has no board');
});

it('lists the jobs of the agents through the native Window binding, and none from a window before them', async () => {
  const jobs = [{ id: 'archive', kind: 'archive', agent: 'archivist' }];
  const AgentJobs = vi.fn(async () => jobs);
  vi.stubGlobal('go', { gui: { Window: { AgentJobs } } });
  vi.stubGlobal('runtime', { EventsOn: vi.fn() });
  expect(await connect()!.agents.AgentJobs()).toBe(jobs);
  vi.stubGlobal('go', { gui: { Window: {} } });
  await expect(connect()!.agents.AgentJobs()).rejects.toThrow('this ouro lists no jobs');
});

it('lists the memories through the native Window binding, and none from a window before them', async () => {
  const memories = { memories: [{ id: 'm1', topic: 'core', key: 'k', content: 'c', updated: '2026-11-20T08:00:00Z' }], total: 1, hidden: 0 };
  const Memories = vi.fn(async () => memories);
  vi.stubGlobal('go', { gui: { Window: { Memories } } });
  vi.stubGlobal('runtime', { EventsOn: vi.fn() });
  expect(await connect()!.memories.Memories()).toBe(memories);
  vi.stubGlobal('go', { gui: { Window: {} } });
  await expect(connect()!.memories.Memories()).rejects.toThrow('this ouro lists no memories');
});

it('is no host outside the window', () => {
  expect(connect()).toBeNull();
});
