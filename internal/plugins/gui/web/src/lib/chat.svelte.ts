import type { Link, State, WireEvent } from './wire';

/** What a line of the transcript is. */
export type Role = 'owner' | 'agent' | 'tool' | 'error' | 'note' | 'question' | 'picture';

/** One line of the transcript. */
export interface Entry {
  id: number;
  role: Role;
  text: string;
  at?: string;
  /** The answer is still growing: its pieces arrived one by one. */
  streaming?: boolean;
  tool?: string;
  callId?: string;
  done?: boolean;
  failed?: boolean;
  /** A question the thread asks: the answers to choose from. */
  options?: string[];
  recommended?: string;
  /** A question that waits for the owner, or what they answered. */
  open?: boolean;
  answered?: string;
}

/** Whether the window can reach the node, and whether it is starting anew. */
export type Status = 'loading' | 'ready' | 'offline' | 'restarting';

const RECONNECT = [300, 600, 1200, 2400, 4800, 9600];

const wait = (ms: number) => new Promise<void>((resolve) => setTimeout(resolve, ms));

function reason(error: unknown): string {
  if (error instanceof Error) return error.message;
  return String(error);
}

/**
 * The thread, as the window shows it: the events the Go side passes on, folded
 * into the lines of a chat, and what the owner does with it.
 *
 * The store owns no transport of its own: it is handed the link to the native
 * window, so that a test drives it with a scripted one.
 */
export class Chat {
  readonly #link: Link;
  readonly #delays: number[];
  #next = 1;
  #retrying = false;
  #disposed = false;
  #ends = 0;
  #generation = 0;
  #pending: WireEvent[] | null = null;
  #before = 0;
  /** The build of the page this window runs; empty until it is read. */
  #assets = '';

  hasMore = $state(false);
  loadingOlder = $state(false);
  historyError = $state('');

  state = $state<State | null>(null);
  entries = $state<Entry[]>([]);
  queued = $state<string[]>([]);
  status = $state<Status>('loading');
  busy = $state(false);
  /** The thread itself answers, not only the sessions it handed work to. */
  own = $state(false);
  title = $state('');
  error = $state('');
  sending = $state(false);

  constructor(link: Link, delays: number[] = RECONNECT) {
    this.#link = link;
    this.#delays = delays;
  }

  /** Opens the thread and listens to what it tells from now on. */
  async start(): Promise<void> {
    const { transport } = this.#link;
    transport.onEvents((events) => this.receive(events));
    transport.onEnded(() => this.ended());
    transport.onRestarting(() => this.restarting());
    try {
      this.state = await this.#link.bridge.InitialState();
    } catch (error) {
      this.fail(error);
      return;
    }
    await this.open();
  }

  /** Opens the thread again: on start, and once the stream ended and the node
   * came back. What is shown is replaced by what the thread tells anew. */
  async open(): Promise<void> {
    const ends = this.#ends;
    try {
      if (!(await this.snapshot())) return;
      // The stream may have ended while the snapshot was on its way, before
      // the page could show it as ready: that scroll would never move again.
      if (this.#ends !== ends) {
        this.ended();
        return;
      }
      this.status = 'ready';
      this.error = '';
      void this.assets();
    } catch (error) {
      this.fail(error);
    }
  }

  /** Sends text to the thread: a message, or the answer to its question, or,
   * while an answer is on its way, what it is to take next. */
  async send(text: string): Promise<boolean> {
    const body = text.trim();
    if (!body || this.sending) return false;
    this.sending = true;
    this.error = '';
    try {
      await this.#link.bridge.Send(body);
      return true;
    } catch (error) {
      this.error = reason(error);
      return false;
    } finally {
      this.sending = false;
    }
  }

  /** Stops the answer on its way, as the terminal UI does. */
  async stop(): Promise<void> {
    this.error = '';
    try {
      await this.#link.bridge.Stop();
    } catch (error) {
      this.error = reason(error);
    }
  }

  /** Lets go of the page: no reconnect runs after it. */
  dispose(): void {
    this.#disposed = true;
  }

  /** A page is folded in isolation: old status events must never roll back
   * live state. Existing entries (including in-flight answers) keep their IDs
   * and objects. Turn-aligned pages need no cross-page answer folding. */
  async loadOlder(): Promise<void> {
    if (!this.hasMore || this.loadingOlder || this.#disposed || this.#pending) return;
    const generation = this.#generation;
    const before = this.#before;
    this.loadingOlder = true;
    this.historyError = '';
    try {
      const page = await this.#link.bridge.History(before);
      if (generation !== this.#generation || this.#disposed) return;
      if (page.before >= before || page.before < 0) throw new Error('History cursor did not advance');
      const older = new Chat(this.#link, []);
      older.#next = this.#next;
      older.replace(page.events);
      this.#next = older.#next;
      // Historical questions are not actionable; only the current snapshot
      // and live stream own the pending question state.
      for (const entry of older.entries) {
        if (entry.role === 'question') entry.open = false;
        if (entry.streaming) entry.streaming = false;
      }
      this.entries = [...older.entries, ...this.entries];
      this.#before = page.before;
      this.hasMore = page.has_more;
    } catch (error) {
      if (generation === this.#generation) this.historyError = reason(error);
    } finally {
      if (generation === this.#generation) this.loadingOlder = false;
    }
  }

  private async snapshot(): Promise<boolean> {
    const generation = ++this.#generation;
    this.loadingOlder = false;
    this.historyError = '';
    this.#pending = [];
    try {
      const snapshot = await this.#link.bridge.Open();
      if (generation !== this.#generation || this.#disposed) return false;
      this.replace(snapshot.events);
      this.#before = snapshot.before;
      this.hasMore = snapshot.has_more;
      return true;
    } finally {
      if (generation === this.#generation) {
        const pending = this.#pending ?? [];
        this.#pending = null;
        if (!this.#disposed) this.receive(pending);
      }
    }
  }

  private receive(events: WireEvent[]): void {
    if (this.#pending) {
      this.#pending.push(...events);
      return;
    }
    for (const event of events) this.apply(event);
  }

  private replace(events: WireEvent[]): void {
    this.entries = [];
    this.queued = [];
    this.busy = false;
    this.own = false;
    this.title = '';
    for (const event of events) this.apply(event);
  }

  private fail(error: unknown): void {
    this.status = 'offline';
    this.error = reason(error);
  }

  /** The build of the page the node serves, once the node answers again: the
   * page kept the one it came with, and another one loads the page anew, so
   * that a newer build reaches the window that stayed open. */
  private async assets(): Promise<void> {
    const read = this.#link.bridge.Assets;
    if (!read) return;
    let version: string;
    try {
      version = await read();
    } catch {
      // A host that cannot say which build it serves says nothing.
      return;
    }
    if (!version || this.#disposed) return;
    if (this.#assets === '') {
      this.#assets = version;
      return;
    }
    if (this.#assets !== version) this.reload();
  }

  /** Loads the page of the new build: what is shown is what the node serves
   * then, not what this page took with it. */
  private reload(): void {
    const { reload } = this.#link;
    if (reload) {
      reload();
      return;
    }
    const where = globalThis.location;
    if (where && typeof where.reload === 'function') where.reload();
  }

  /** The node goes over into a new build: the window stays open, what is
   * shown stays readable, and the thread is opened again on the node that
   * runs, as after a stream that ended. */
  private restarting(): void {
    this.status = 'restarting';
    this.busy = false;
    this.error = '';
    void this.reconnect();
  }

  /** The live stream of the thread closed: the node starts anew, or it is
   * gone. Either way the page opens the thread again until it answers. */
  private ended(): void {
    this.#ends++;
    this.busy = false;
    if (this.status !== 'restarting') this.status = 'offline';
    void this.reconnect();
  }

  private async reconnect(): Promise<void> {
    if (this.#retrying) return;
    this.#retrying = true;
    try {
      for (const delay of this.#delays) {
        await wait(delay);
        if (this.#disposed) return;
        try {
          if (!(await this.snapshot())) return;
          this.status = 'ready';
          this.error = '';
          void this.assets();
          return;
        } catch {
          // The node comes back after a restart; the next wait tries again.
        }
      }
      // The node did not come back: what was shown stays, and the owner may
      // try again, as after a connection that was lost.
      if (!this.#disposed && this.status !== 'ready') this.status = 'offline';
    } finally {
      this.#retrying = false;
    }
  }

  private push(entry: Omit<Entry, 'id'>): Entry {
    const line: Entry = { ...entry, id: this.#next++ };
    this.entries.push(line);
    return line;
  }

  private last(): Entry | undefined {
    return this.entries[this.entries.length - 1];
  }

  /** Folds one event into the transcript, as the terminal UI folds it into
   * its conversation. Kinds the window has no place for are left out. */
  private apply(event: WireEvent): void {
    const text = event.text ?? '';
    switch (event.kind) {
      case 'message':
        this.push({ role: 'owner', text, at: event.at });
        this.queued = this.queued.slice(1);
        this.busy = true;
        break;
      case 'queued':
        this.queued.push(text);
        break;
      case 'unqueued':
        this.queued = this.queued.slice(0, -1);
        break;
      case 'title':
        this.title = text;
        break;
      case 'say': {
        const last = this.last();
        if (last?.streaming) last.streaming = false;
        this.push({ role: 'agent', text, at: event.at });
        break;
      }
      case 'answering': {
        const last = this.last();
        if (last?.role === 'agent' && last.streaming) last.text += text;
        else this.push({ role: 'agent', text, streaming: true, at: event.at });
        this.busy = true;
        break;
      }
      case 'answer': {
        const last = this.last();
        if (last?.role === 'agent' && last.streaming) {
          last.text = text;
          last.streaming = false;
        } else {
          this.push({ role: 'agent', text, at: event.at });
        }
        this.busy = false;
        this.own = false;
        break;
      }
      case 'failed':
        this.push({ role: 'error', text, at: event.at });
        this.busy = false;
        this.own = false;
        break;
      case 'canceled':
        this.push({ role: 'note', text: text || 'stopped', at: event.at });
        this.busy = false;
        this.own = false;
        break;
      case 'step': {
        if (event.done && event.call_id) {
          const open = this.entries.findLast((entry) => entry.role === 'tool' && entry.callId === event.call_id);
          if (open) {
            open.text = text || open.text;
            open.done = true;
            open.failed = !!event.failed;
            break;
          }
        }
        this.push({ role: 'tool', text: text || event.tool || '', tool: event.tool, callId: event.call_id, done: !!event.done, failed: !!event.failed, at: event.at });
        break;
      }
      case 'picture':
        // The agent showed a picture the window keeps and serves itself: the
        // text is the name of the file, and the line is the same in the
        // window and in the page of the thread.
        this.push({ role: 'picture', text, at: event.at });
        break;
      case 'asked': {
        if (event.done) {
          const open = this.entries.findLast((entry) => entry.role === 'question' && entry.open);
          if (open) {
            open.open = false;
            open.answered = text;
          }
          break;
        }
        this.push({
          role: 'question',
          text,
          options: event.options ?? [],
          recommended: event.recommended,
          open: true,
          at: event.at,
        });
        break;
      }
      case 'working':
        this.busy = (event.n ?? 0) > 0;
        this.own = this.busy && !!event.own;
        break;
      default:
        break;
    }
  }
}
