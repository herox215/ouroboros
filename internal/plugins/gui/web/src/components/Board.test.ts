import { beforeEach, describe, expect, it } from 'vitest';
import { fireEvent, render, waitFor } from '@testing-library/svelte';
import { tick } from 'svelte';
import BoardView from './Board.svelte';
import { Board } from '../lib/board.svelte';
import { setLocale } from '../lib/i18n';
import type {
  AgentInfo,
  BoardBridge,
  BoardConfig,
  BoardItem,
  BoardSummary,
  BoardView as View,
  Lane,
  TriggerRule,
} from '../lib/wire';

const at = (minutes: number) => new Date(Date.now() - minutes * 60_000).toISOString();

const CONFIG: BoardConfig = {
  id: 'local',
  name: 'Local Board',
  source: 'local',
  listen_mentions: true,
};

const SUMMARY: BoardSummary = {
  id: CONFIG.id,
  name: CONFIG.name,
  source: CONFIG.source,
  active: 3,
  total: 4,
  config: CONFIG,
};

const LANES: Lane[] = [
  { id: 'done', name: 'Done', terminal: true, order: 4 },
  { id: 'new', name: 'New', order: 0 },
  { id: 'ready', name: 'Ready', order: 1 },
  { id: 'review', name: 'Code Review', order: 3 },
  { id: 'progress', name: 'In Progress', order: 2 },
];

const full = (): View => ({
  config: CONFIG,
  lanes: LANES,
  items: [
    {
      id: '4',
      key: 'local#4',
      board_id: 'local',
      title: 'Search',
      lane_id: 'new',
      created: at(10),
      updated: at(1),
    },
    {
      id: '1',
      key: 'local#1',
      board_id: 'local',
      title: 'Dark mode',
      lane_id: 'new',
      url: 'https://git.example.com/team/app/issues/1',
      created: at(20),
      updated: at(5),
      comments: [{ id: 'c1', author: 'thread', body: 'Initial note', created: at(5) }],
      reviews: [
        {
          id: 'pr-1',
          number: 12,
          title: 'feat: dark mode',
          state: 'open',
          head_branch: 'feat/dark-mode',
          check_state: 'success',
        },
      ],
    },
    {
      id: '2',
      key: 'local#2',
      board_id: 'local',
      title: 'Export',
      lane_id: 'review',
      created: at(200),
      updated: at(90),
      comments: [
        { id: 'c1', author: 'session aaaaaaaa11111111', body: 'moved to review', created: at(100) },
        { id: 'c2', author: 'thread', body: 'a semicolon,\nand UTF-8', created: at(95) },
      ],
    },
    {
      id: '3',
      key: 'local#3',
      board_id: 'local',
      title: 'Typo',
      lane_id: 'done',
      created: at(3100),
      updated: at(3000),
      comments: [
        { id: 'c1', author: 'thread', body: 'check footer', created: at(3050) },
        { id: 'c2', author: 'board', body: 'done', created: at(3000) },
      ],
    },
  ],
  sessions: {
    s1: {
      session_id: '0123456789abcdef',
      item_id: '1',
      agent_id: 'agent-2f288108',
      last_active: at(5),
      active: true,
    },
    s2: {
      session_id: 'aaaaaaaa11111111',
      item_id: '2',
      agent_id: 'agent-2f288108',
      last_active: at(100),
      active: false,
    },
    s3: {
      session_id: 'bbbbbbbb22222222',
      item_id: '2',
      agent_id: 'thread',
      last_active: at(95),
      active: true,
    },
  },
  worktrees: {
    'local#2': {
      item_id: '2',
      path: '/srv/app/.worktrees/export',
      branch: 'feat/export',
      protected: true,
      protection_reason: 'open PR',
    },
  },
  last_sync: at(2),
});

const detailed = (): BoardItem => ({
  id: '2',
  key: 'local#2',
  board_id: 'local',
  title: 'Export',
  body: 'The table as **CSV**.',
  lane_id: 'review',
  url: 'https://git.example.com/team/app/issues/2',
  created: at(200),
  updated: at(90),
  reviews: [
    {
      id: 'pr-2',
      number: 19,
      title: 'feat: csv export',
      state: 'open',
      head_branch: 'feat/export',
      check_state: 'pending',
      url: 'https://git.example.com/team/app/pulls/19',
    },
  ],
  comments: [
    { id: 'c1', author: 'session aaaaaaaa11111111', body: 'moved from new to review', created: at(100) },
    { id: 'c2', author: 'thread', body: 'a semicolon,\nand UTF-8', created: at(95) },
  ],
});

function makeBridge(over: Partial<BoardBridge> = {}): BoardBridge {
  let rules: TriggerRule[] = [];
  return {
    Boards: async () => [SUMMARY],
    Board: async () => full(),
    Ticket: async () => detailed(),
    SaveBoard: async (cfg) => cfg,
    DeleteBoard: async () => {},
    SyncBoard: async () => ({ lanes: LANES, items: full().items, changed: false }),
    BoardRules: async () => rules,
    SaveBoardRule: async (_boardID, rule) => {
      const idx = rules.findIndex((r) => r.id === rule.id);
      if (idx >= 0) rules = rules.map((r, i) => (i === idx ? rule : r));
      else rules = [...rules, rule];
      return rule;
    },
    ToggleBoardRule: async (_boardID, ruleID, enabled) => {
      rules = rules.map((r) => (r.id === ruleID ? { ...r, enabled } : r));
      return rules.find((r) => r.id === ruleID)!;
    },
    DeleteBoardRule: async (_boardID, ruleID) => {
      rules = rules.filter((r) => r.id !== ruleID);
    },
    Accounts: async () => [],
    AddAccount: async () => {
      throw new Error('unused');
    },
    RenameAccount: async () => {
      throw new Error('unused');
    },
    RemoveAccount: async () => {},
    ...over,
  };
}

function mount(
  bridge: Partial<BoardBridge> = {},
  extra: { names?: Record<string, string>; agents?: AgentInfo[] } = {},
) {
  const board = new Board(makeBridge(bridge));
  const rendered = render(BoardView, { props: { board, ...extra } });
  return { board, ...rendered };
}

const texts = (container: Element, selector: string) =>
  [...container.querySelectorAll(selector)].map((node) => (node.textContent ?? '').replace(/\s+/g, ' ').trim());

describe('Board', () => {
  beforeEach(() => setLocale('en'));

  it('shows no boards configured when empty, and reading status while a board view loads', async () => {
    const { board, container } = mount({});
    expect(texts(container, '.empty-title')).toEqual(['No boards configured']);
    expect(container.querySelector('.lanes')).toBeNull();

    // Once boards list is known but view has not loaded yet, it shows loading status.
    await board.refreshBoards();
    await tick();
    expect(container.querySelector('[role="status"]')?.textContent).toBe('Reading the board …');

    await board.refresh();
    await tick();
    expect(container.querySelector('[role="status"]')).toBeNull();
    expect(container.querySelector('.lanes')).not.toBeNull();
  });

  it('shows dynamic lanes sorted by order with tickets, sessions, reviews, and worktrees', async () => {
    const { board, container } = mount({}, { names: { thread: 'pythia', 'agent-2f288108': 'Jeff' } });
    await board.refresh();
    await tick();

    expect(container.querySelector('.board-bar-title h2')?.textContent).toBe('Local Board');
    expect(container.querySelector('.source-badge')?.textContent).toBe('local');
    // Lanes are sorted by order (0..4), not input array order.
    expect(texts(container, '.lane-head h2')).toEqual(['New', 'Ready', 'In Progress', 'Code Review', 'Done']);
    expect(texts(container, '.lane-count')).toEqual(['2', '0', '0', '1', '1']);
    expect(texts(container, '.lane[data-column="new"] .card-title')).toEqual(['Search', 'Dark mode']);
    expect(texts(container, '.lane[data-column="ready"] .lane-empty')).toEqual(['Nothing here']);

    // The lane names its heading for assistive tech.
    const lane = container.querySelector('.lane[data-column="review"]') as HTMLElement;
    expect(document.getElementById(lane.getAttribute('aria-labelledby') ?? '')?.textContent).toBe('Code Review');

    const [search, dark] = [...container.querySelectorAll('.lane[data-column="new"] .card')];
    expect(texts(search, '.card-id')).toEqual(['local#4']);
    expect(search.querySelector('.card-work')).toBeNull();
    expect(texts(search, '.card-meta')).toEqual(['changed 1 min. ago']);

    expect(texts(dark, '.card-work')).toEqual(['Jeff · 5 min. ago']);
    expect(texts(dark, '.review-badge')).toEqual(['PR#12 open · feat/dark-mode (success)']);
    expect(texts(dark, '.card-meta')).toEqual(['changed 5 min. ago 1 note']);

    const exportCard = container.querySelector('.lane[data-column="review"] .card') as HTMLElement;
    expect(texts(exportCard, '.card-work')).toEqual(['pythia · 1 hr. ago']);
    expect(texts(exportCard, '.card-worktree')).toEqual(['⎇ feat/export 🔒']);
    expect(texts(exportCard, '.card-meta')).toEqual(['changed 1 hr. ago 2 notes']);
    expect(texts(container, '.lane[data-column="done"] .card-meta')).toEqual(['changed 2 days ago 2 notes']);
    expect(texts(container, '.board-foot')).toEqual(['Last synced 2 min. ago']);
  });

  it('invites to the first ticket on a board that has none', async () => {
    const empty: View = { config: CONFIG, lanes: LANES, items: [] };
    const { board, container } = mount({ Board: async () => empty });
    await board.refresh();
    await tick();
    expect(container.querySelector('.lanes')).toBeNull();
    expect(texts(container, '.empty-title')).toEqual(['No tickets yet']);
  });

  it('says why the board cannot be read, and keeps what it showed', async () => {
    let fail = true;
    const { board, container } = mount({
      Board: async () => {
        if (fail) throw new Error('the board is broken');
        return full();
      },
    });
    await board.refresh();
    await tick();
    expect(texts(container, '[role="alert"]')).toEqual(['The board cannot be read: the board is broken']);
    expect(container.querySelector('[role="status"]')).toBeNull();
    fail = false;
    await board.refresh();
    fail = true;
    await board.refresh();
    await tick();
    expect(container.querySelector('[role="alert"]')).not.toBeNull();
    expect(container.querySelectorAll('.card')).toHaveLength(4);
  });

  it('opens a ticket from its card, and closes it with Escape or its button', async () => {
    const { board, container } = mount({});
    await board.refresh();
    await tick();
    expect(container.querySelector('[role="dialog"]')).toBeNull();
    const card = container.querySelector('.lane[data-column="review"] .card') as HTMLButtonElement;
    expect(card.getAttribute('aria-expanded')).toBe('false');
    await fireEvent.click(card);
    await waitFor(() => expect(container.querySelector('#ticket-title')?.textContent).toBe('Export'));
    expect(board.opened).toBe('2');
    expect(card.getAttribute('aria-expanded')).toBe('true');
    const dialog = container.querySelector('[role="dialog"]') as HTMLElement;
    expect(document.getElementById(dialog.getAttribute('aria-labelledby') ?? '')?.textContent).toBe('Export');
    // The panel takes focus, and gives it back to the card it came from.
    const closer = dialog.querySelector('.ticket-close') as HTMLButtonElement;
    expect(document.activeElement).toBe(closer);
    expect(closer.getAttribute('aria-label')).toBe('Close the ticket');
    await fireEvent.keyDown(window, { key: 'a' });
    expect(container.querySelector('[role="dialog"]')).not.toBeNull();
    await fireEvent.keyDown(window, { key: 'Escape' });
    expect(container.querySelector('[role="dialog"]')).toBeNull();
    expect(board.opened).toBeNull();
    expect(document.activeElement).toBe(card);
    await fireEvent.click(card);
    await waitFor(() => expect(container.querySelector('.ticket-close')).not.toBeNull());
    await fireEvent.click(container.querySelector('.ticket-close') as HTMLButtonElement);
    expect(container.querySelector('[role="dialog"]')).toBeNull();
    expect(document.activeElement).toBe(card);
  });

  it('shows the ticket in full: body, linked reviews, worktree, sessions and notes', async () => {
    const { board, container } = mount({}, { names: { thread: 'pythia', 'agent-2f288108': 'Jeffrey' } });
    await board.refresh();
    await board.open('2');
    await tick();
    const dialog = container.querySelector('[role="dialog"]') as HTMLElement;
    expect(texts(dialog, '.ticket-id')).toEqual(['local#2 Code Review Open external link ↗']);
    expect(dialog.querySelector('.chip')?.getAttribute('data-column')).toBe('review');
    expect(texts(dialog, '.ticket-meta')).toEqual(['created 3 hr. ago changed 1 hr. ago']);
    expect(texts(dialog, '.ticket-part h3')).toEqual([
      'What is to be done',
      'Linked Pull / Merge Requests',
      'Worktree',
      'Sessions',
      'Notes',
    ]);
    expect(dialog.querySelector('.ticket-part .markdown strong')?.textContent).toBe('CSV');
    expect(dialog.querySelector('.ticket-directory')?.textContent).toContain('feat/export · /srv/app/.worktrees/export');
    expect(dialog.querySelector('.ticket-directory')?.textContent).toContain('open PR');
    expect(texts(dialog, '.run-agent')).toEqual(['Jeffrey', 'pythia']);
    expect(texts(dialog, '.note-head')).toEqual(['Thread 1 hr. ago', 'Session aaaaaaaa 1 hr. ago']);
  });

  it('says that no session or note exists on a fresh ticket', async () => {
    const fresh: BoardItem = {
      id: '4',
      key: 'local#4',
      board_id: 'local',
      title: 'Search',
      body: 'Over all notes.',
      lane_id: 'new',
      created: at(1),
      updated: at(1),
    };
    const { board, container } = mount({ Ticket: async () => fresh });
    await board.refresh();
    await board.open('4');
    await tick();
    const dialog = container.querySelector('[role="dialog"]') as HTMLElement;
    expect(texts(dialog, '.ticket-none')).toEqual(['No session has worked on it yet.', 'Nothing was noted yet.']);
  });

  it('says that it reads the ticket, and why it cannot', async () => {
    let fail: Error | null = null;
    let release!: (ticket: BoardItem) => void;
    const { board, container } = mount({
      Ticket: () => (fail ? Promise.reject(fail) : new Promise<BoardItem>((resolve) => (release = resolve))),
    });
    await board.refresh();
    const opening = board.open('2');
    await tick();
    const dialog = container.querySelector('[role="dialog"]') as HTMLElement;
    expect(texts(dialog, '.ticket-id')).toEqual(['2']);
    expect(texts(dialog, '[role="status"]')).toEqual(['Reading the ticket …']);
    expect(dialog.querySelector('#ticket-title')?.textContent).toBe('');
    release(detailed());
    await opening;
    await tick();
    expect(dialog.querySelector('[role="status"]')).toBeNull();
    // A ticket that is gone says so, over what was shown of it.
    fail = new Error('the board has no ticket 2 any more');
    await board.refresh();
    await tick();
    expect(texts(dialog, '[role="alert"]')).toEqual(['the board has no ticket 2 any more']);
    expect(dialog.querySelector('#ticket-title')?.textContent).toBe('Export');
    // One that never came says only why.
    board.close();
    await board.open('9');
    await tick();
    const gone = container.querySelector('[role="dialog"]') as HTMLElement;
    expect(texts(gone, '[role="alert"]')).toEqual(['the board has no ticket 2 any more']);
    expect(gone.querySelector('[role="status"]')).toBeNull();
    expect(gone.querySelector('.ticket-part')).toBeNull();
  });

  it('gives no focus back when the ticket was opened by another way', async () => {
    const { board, container } = mount({});
    await board.refresh();
    await board.open('2');
    await tick();
    await fireEvent.click(container.querySelector('.ticket-close') as HTMLButtonElement);
    expect(board.opened).toBeNull();
  });

  it('updates displayed agent name when names prop changes', async () => {
    const { board, container, rerender } = mount({}, { names: { thread: 'pythia' } });
    await board.refresh();
    await waitFor(() => expect(container.querySelectorAll('.card-work')).toHaveLength(2));
    expect(texts(container, '.card-work')).toEqual(['agent-2f288108 · 5 min. ago', 'pythia · 1 hr. ago']);

    await rerender({ board, names: { thread: 'pythia', 'agent-2f288108': 'Jeffrey' } });
    expect(texts(container, '.card-work')).toEqual(['Jeffrey · 5 min. ago', 'pythia · 1 hr. ago']);
  });

  it('manages inline trigger rules: add, toggle, and delete', async () => {
    const agents: AgentInfo[] = [
      { id: 'thread', kind: 'thread', name: 'pythia' },
      { id: 'agent-dev', kind: 'custom', name: 'Coder' },
      { id: 'archivist', kind: 'archivist', name: 'Archivist', reserved: true },
    ];
    const { board, container } = mount({}, { names: { thread: 'pythia', 'agent-dev': 'Coder' }, agents });
    await board.refresh();
    await tick();

    const rulesBtn = [...container.querySelectorAll('.board-bar-actions button')].find((b) =>
      b.textContent?.includes('Rules / Automation'),
    ) as HTMLButtonElement;
    expect(rulesBtn.textContent?.trim()).toBe('Rules / Automation (0)');
    await fireEvent.click(rulesBtn);
    expect(container.querySelector('.rules-panel')).not.toBeNull();
    expect(container.querySelector('.rules-panel .lane-empty')?.textContent).toBe(
      'No automation rules configured for this board.',
    );

    // Add a new rule.
    const addBtn = [...container.querySelectorAll('.rules-head button')].find((b) =>
      b.textContent?.includes('Add rule'),
    ) as HTMLButtonElement;
    await fireEvent.click(addBtn);
    const form = container.querySelector('.rule-form') as HTMLFormElement;
    // Reserved archivist should not appear in assignable agents dropdown.
    const selects = [...form.querySelectorAll('select')] as HTMLSelectElement[];
    const agentOptions = [...selects[2].options].map((o) => o.textContent);
    expect(agentOptions).toEqual(['pythia', 'Coder']);

    await fireEvent.change(selects[2], { target: { value: 'agent-dev' } });
    await fireEvent.input(form.querySelector('input[type="text"]') as HTMLInputElement, {
      target: { value: 'Implement ticket' },
    });
    await fireEvent.input(form.querySelector('textarea') as HTMLTextAreaElement, {
      target: { value: 'Work on the issue and open a PR.' },
    });
    await fireEvent.submit(form);
    await waitFor(() => expect(container.querySelectorAll('.rule-row')).toHaveLength(1));
    expect(texts(container, '.rule-row')).toEqual([
      'Implement ticket Lane enter · new Coder Work on the issue and open a PR. Settings Delete',
    ]);

    // Toggle rule disabled.
    const toggle = container.querySelector('.rule-toggle input[type="checkbox"]') as HTMLInputElement;
    expect(toggle.checked).toBe(true);
    await fireEvent.click(toggle);
    await waitFor(() => expect(container.querySelector('.rule-row')?.classList.contains('disabled')).toBe(true));

    // Delete rule.
    const delBtn = container.querySelector('.rule-row-actions .danger') as HTMLButtonElement;
    await fireEvent.click(delBtn);
    await waitFor(() => expect(container.querySelectorAll('.rule-row')).toHaveLength(0));
  });
});
