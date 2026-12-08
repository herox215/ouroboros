import type {
  AddAccountInput,
  BoardBridge,
  BoardConfig,
  BoardItem,
  BoardSummary,
  BoardView,
  ForgeAccount,
  TriggerRule,
} from './wire';

/** How often the window reads the active board again while it shows it. */
const EVERY = 4000;

function reason(error: unknown): string {
  if (error instanceof Error) return error.message;
  return String(error);
}

/**
 * Multi-board state store: configured boards, active board snapshot, trigger
 * rules, verified forge accounts, and the opened item detail panel.
 */
export class Board {
  readonly #bridge: BoardBridge;
  readonly #every: number;
  #timer: ReturnType<typeof setInterval> | null = null;
  #asked = 0;

  /** All configured boards for multi-board navigation. */
  boards = $state<BoardSummary[]>([]);
  /** Active board ID, '' when none is configured. */
  selected = $state('');
  /** Current board snapshot (lanes, items, sessions, worktrees, config). */
  view = $state<BoardView | null>(null);
  /** Trigger rules for the active board. */
  rules = $state<TriggerRule[]>([]);
  /** Verified forge platform accounts. */
  accounts = $state<ForgeAccount[]>([]);
  /** Why the board could not be read, '' when it could. */
  error = $state('');
  /** Why the last mutation failed, '' when it did not. */
  actionError = $state('');
  /** True while a manual sync is running. */
  syncing = $state(false);
  /** True while a board/rule/account save or delete is running. */
  saving = $state(false);
  /** The opened item ID on the active board. */
  opened = $state<string | null>(null);
  ticket = $state<BoardItem | null>(null);
  ticketError = $state('');
  /** Timestamp of the last refresh for relative time rendering. */
  now = $state(Date.now());

  constructor(bridge: BoardBridge, every = EVERY) {
    this.#bridge = bridge;
    this.#every = every;
  }

  /** Starts polling the active board every few seconds. */
  start(): void {
    if (this.#timer) return;
    void this.refresh();
    this.#timer = setInterval(() => void this.refresh(), this.#every);
  }

  /** Stops polling. */
  stop(): void {
    if (this.#timer) clearInterval(this.#timer);
    this.#timer = null;
  }

  /** Selects a board by ID and refreshes its view and rules. */
  select(id: string): void {
    if (this.selected === id && this.view?.config?.id === id) return;
    this.selected = id;
    this.close();
    void this.refresh();
  }

  /** Refreshes the list of configured boards for sidebar navigation. */
  async refreshBoards(): Promise<void> {
    try {
      const list = await this.#bridge.Boards();
      this.boards = list ?? [];
      if (this.boards.length === 0) {
        this.selected = '';
      } else if (!this.selected || !this.boards.some((b) => b.id === this.selected)) {
        this.selected = this.boards[0].id;
      }
    } catch {
      // Sidebar navigation refresh is best-effort.
    }
  }

  /** Refreshes configured boards, active board view, rules, and opened item. */
  async refresh(): Promise<void> {
    try {
      const list = await this.#bridge.Boards();
      this.boards = list ?? [];
      if (this.boards.length === 0) {
        this.selected = '';
        this.view = null;
        this.rules = [];
        this.error = '';
      } else {
        if (!this.selected || !this.boards.some((b) => b.id === this.selected)) {
          this.selected = this.boards[0].id;
        }
        const [view, rules] = await Promise.all([
          this.#bridge.Board(this.selected),
          this.#bridge.BoardRules(this.selected),
        ]);
        this.view = view;
        this.rules = rules ?? [];
        this.error = '';
      }
    } catch (error) {
      this.error = reason(error);
    }
    this.now = Date.now();
    if (this.opened !== null && this.selected) {
      await this.#load(this.selected, this.opened);
    }
  }

  /** Triggers an incremental sync for the given or active board. */
  async sync(id = this.selected): Promise<void> {
    if (!id || this.syncing) return;
    this.syncing = true;
    this.actionError = '';
    try {
      await this.#bridge.SyncBoard(id);
      await this.refresh();
    } catch (error) {
      this.actionError = reason(error);
    } finally {
      this.syncing = false;
    }
  }

  /** Creates or updates a board configuration via the node service. */
  async saveBoard(cfg: BoardConfig): Promise<BoardConfig | null> {
    this.saving = true;
    this.actionError = '';
    try {
      const saved = await this.#bridge.SaveBoard(cfg);
      this.selected = saved.id;
      await this.refresh();
      return saved;
    } catch (error) {
      this.actionError = reason(error);
      return null;
    } finally {
      this.saving = false;
    }
  }

  /** Deletes a configured board via the node service. */
  async deleteBoard(id: string): Promise<boolean> {
    this.saving = true;
    this.actionError = '';
    try {
      await this.#bridge.DeleteBoard(id);
      if (this.selected === id) {
        this.selected = '';
        this.close();
      }
      await this.refresh();
      return true;
    } catch (error) {
      this.actionError = reason(error);
      return false;
    } finally {
      this.saving = false;
    }
  }

  /** Saves (creates or updates) a trigger rule on boardID. */
  async saveRule(boardID: string, rule: TriggerRule): Promise<TriggerRule | null> {
    this.saving = true;
    this.actionError = '';
    try {
      const saved = await this.#bridge.SaveBoardRule(boardID, rule);
      await this.refresh();
      return saved;
    } catch (error) {
      this.actionError = reason(error);
      return null;
    } finally {
      this.saving = false;
    }
  }

  /** Enables or disables a trigger rule on boardID. */
  async toggleRule(boardID: string, ruleID: string, enabled: boolean): Promise<boolean> {
    this.saving = true;
    this.actionError = '';
    try {
      await this.#bridge.ToggleBoardRule(boardID, ruleID, enabled);
      await this.refresh();
      return true;
    } catch (error) {
      this.actionError = reason(error);
      return false;
    } finally {
      this.saving = false;
    }
  }

  /** Deletes a trigger rule on boardID. */
  async deleteRule(boardID: string, ruleID: string): Promise<boolean> {
    this.saving = true;
    this.actionError = '';
    try {
      await this.#bridge.DeleteBoardRule(boardID, ruleID);
      await this.refresh();
      return true;
    } catch (error) {
      this.actionError = reason(error);
      return false;
    } finally {
      this.saving = false;
    }
  }

  /** Refreshes the list of verified forge accounts. */
  async refreshAccounts(): Promise<void> {
    try {
      const list = await this.#bridge.Accounts();
      this.accounts = list ?? [];
      this.actionError = '';
    } catch (error) {
      this.actionError = reason(error);
    }
  }

  /** Verifies and adds a forge platform account. */
  async addAccount(input: AddAccountInput): Promise<ForgeAccount | null> {
    this.saving = true;
    this.actionError = '';
    try {
      const payload: AddAccountInput = { ...input, BaseURL: input.base_url };
      const acc = await this.#bridge.AddAccount(payload);
      await this.refreshAccounts();
      return acc;
    } catch (error) {
      this.actionError = reason(error);
      return null;
    } finally {
      this.saving = false;
    }
  }

  /** Renames an existing forge account. */
  async renameAccount(id: string, name: string): Promise<ForgeAccount | null> {
    this.saving = true;
    this.actionError = '';
    try {
      const acc = await this.#bridge.RenameAccount(id, name);
      await this.refreshAccounts();
      return acc;
    } catch (error) {
      this.actionError = reason(error);
      return null;
    } finally {
      this.saving = false;
    }
  }

  /** Removes a forge account. */
  async removeAccount(id: string): Promise<boolean> {
    this.saving = true;
    this.actionError = '';
    try {
      await this.#bridge.RemoveAccount(id);
      await this.refreshAccounts();
      return true;
    } catch (error) {
      this.actionError = reason(error);
      return false;
    } finally {
      this.saving = false;
    }
  }

  /** Opens the item detail drawer for itemID on the active board. */
  async open(itemID: string): Promise<void> {
    if (!this.selected) return;
    if (this.opened !== itemID) {
      this.ticket = null;
      this.ticketError = '';
    }
    this.opened = itemID;
    await this.#load(this.selected, itemID);
  }

  /** Closes the opened item detail drawer. */
  close(): void {
    this.#asked++;
    this.opened = null;
    this.ticket = null;
    this.ticketError = '';
  }

  async #load(boardID: string, itemID: string): Promise<void> {
    const asked = ++this.#asked;
    try {
      const ticket = await this.#bridge.Ticket(boardID, itemID);
      if (asked !== this.#asked) return;
      this.ticket = ticket;
      this.ticketError = '';
    } catch (error) {
      if (asked !== this.#asked) return;
      this.ticketError = reason(error);
    }
  }
}
