<script lang="ts">
  import type { Board } from '../lib/board.svelte';
  import type { AgentInfo, AgentSession, BoardConfig, BoardItem, BoardSource, EventKind, Lane, TriggerRule, WorktreeState } from '../lib/wire';
  import { t, type Key } from '../lib/i18n';
  import { ago, exact } from '../lib/time';
  import { laneName } from '../lib/boardtext';
  import { agentName } from '../lib/agentkind';
  import TicketPanel from './Ticket.svelte';

  let {
    board,
    names = {},
    agents = [],
  }: {
    board: Board;
    names?: Record<string, string>;
    agents?: AgentInfo[];
  } = $props();

  const lanes = $derived<Lane[]>(
    board.view?.lanes ? [...board.view.lanes].sort((a, b) => a.order - b.order) : [],
  );
  const items = $derived<BoardItem[]>(board.view?.items ?? []);
  const assignableAgents = $derived(agents.filter((a) => !a.reserved));

  let opener: HTMLElement | null = null;
  let rulesOpen = $state(false);
  let editingRule = $state<TriggerRule | null>(null);
  let ruleEvent = $state<EventKind>('lane_enter');
  let ruleLane = $state('');
  let ruleAgent = $state('thread');
  let ruleName = $state('');
  let rulePrompt = $state('');

  let boardModal = $state(false);
  let editingExistingBoard = $state(false);
  let draftID = $state('');
  let draftName = $state('');
  let draftSource = $state<BoardSource>('local');
  let draftPath = $state('');
  let draftBaseURL = $state('');
  let draftRepo = $state('');
  let draftReadAccount = $state('');
  let draftWorkspace = $state('');
  let draftMentions = $state(true);

  $effect(() => {
    void board.refreshAccounts();
  });

  function itemsInLane(laneID: string): BoardItem[] {
    return items.filter((it) => it.lane_id === laneID);
  }

  function sessionsForItem(itemID: string): AgentSession[] {
    const map = board.view?.sessions;
    if (!map) return [];
    return Object.values(map).filter((s) => s.item_id === itemID);
  }

  function worktreeForItem(item: BoardItem): WorktreeState | null {
    const map = board.view?.worktrees;
    if (!map) return null;
    return map[item.key] ?? map[item.id] ?? null;
  }

  function open(item: BoardItem, event: MouseEvent) {
    opener = event.currentTarget as HTMLElement;
    void board.open(item.id);
  }

  function close() {
    board.close();
    opener?.focus();
    opener = null;
  }

  function startNewRule(): void {
    rulesOpen = true;
    editingRule = {
      id: `rule-${Date.now().toString(36)}`,
      name: '',
      enabled: true,
      event: 'lane_enter',
      lane_id: lanes[0]?.id ?? '',
      agent_id: assignableAgents[0]?.id ?? 'thread',
      prompt: '',
    };
    ruleEvent = editingRule.event;
    ruleLane = editingRule.lane_id ?? '';
    ruleAgent = editingRule.agent_id;
    ruleName = '';
    rulePrompt = '';
  }

  function startEditRule(rule: TriggerRule): void {
    rulesOpen = true;
    editingRule = { ...rule };
    ruleEvent = rule.event;
    ruleLane = rule.lane_id ?? '';
    ruleAgent = rule.agent_id;
    ruleName = rule.name ?? '';
    rulePrompt = rule.prompt;
  }

  async function submitRule(event: SubmitEvent): Promise<void> {
    event.preventDefault();
    if (!editingRule || !board.selected || !rulePrompt.trim() || board.saving) return;
    const saved = await board.saveRule(board.selected, {
      id: editingRule.id,
      name: ruleName.trim() || undefined,
      enabled: editingRule.enabled,
      event: ruleEvent,
      lane_id: ruleLane || undefined,
      agent_id: ruleAgent,
      prompt: rulePrompt.trim(),
    });
    if (saved) editingRule = null;
  }

  function openCreateBoard(): void {
    editingExistingBoard = false;
    draftID = '';
    draftName = '';
    draftSource = 'local';
    draftPath = '';
    draftBaseURL = '';
    draftRepo = '';
    draftReadAccount = '';
    draftWorkspace = '';
    draftMentions = true;
    boardModal = true;
  }

  function openEditBoard(cfg: BoardConfig): void {
    editingExistingBoard = true;
    draftID = cfg.id;
    draftName = cfg.name;
    draftSource = cfg.source;
    draftPath = cfg.path ?? '';
    draftBaseURL = cfg.base_url ?? '';
    draftRepo = cfg.repo ?? '';
    draftReadAccount = cfg.read_account ?? '';
    draftWorkspace = cfg.workspace ?? '';
    draftMentions = cfg.listen_mentions;
    boardModal = true;
  }

  async function submitBoard(event: SubmitEvent): Promise<void> {
    event.preventDefault();
    if (!draftID.trim() || !draftName.trim() || board.saving) return;
    const saved = await board.saveBoard({
      id: draftID.trim(),
      name: draftName.trim(),
      source: draftSource,
      path: draftSource === 'markdown' ? draftPath.trim() : undefined,
      base_url: draftSource === 'gitea' || draftBaseURL.trim() ? draftBaseURL.trim() : undefined,
      repo: draftSource === 'gitea' || draftSource === 'github' || draftSource === 'gitlab' ? draftRepo.trim() : undefined,
      read_account: draftSource === 'gitea' || draftSource === 'github' || draftSource === 'gitlab' ? draftReadAccount : undefined,
      workspace: draftWorkspace.trim() || undefined,
      listen_mentions: draftMentions,
      rules: editingExistingBoard ? board.view?.config.rules : undefined,
    });
    if (saved) boardModal = false;
  }

  function eventLabel(kind: EventKind): string {
    return t(`board.event.${kind}` as Key) ?? kind;
  }

  const isRemoteSource = $derived(draftSource === 'gitea' || draftSource === 'github' || draftSource === 'gitlab');
</script>

<section class="board" aria-label={t('board.label')}>
  <header class="board-bar">
    <div class="board-bar-title">
      {#if board.view?.config}
        <h2>{board.view.config.name}</h2>
        <span class="source-badge" data-source={board.view.config.source}>{board.view.config.source}</span>
      {:else}
        <h2>{t('board.label')}</h2>
      {/if}
    </div>
    <div class="board-bar-actions">
      {#if board.view?.config}
        <button type="button" class="board-btn" onclick={() => (rulesOpen = !rulesOpen)}>
          {t('board.rules.title')} ({board.rules.length})
        </button>
        <button type="button" class="board-btn" onclick={() => board.sync()} disabled={board.syncing}>
          {board.syncing ? t('board.syncing') : t('board.sync')}
        </button>
        <button type="button" class="board-btn" onclick={() => openEditBoard(board.view!.config)}>
          {t('board.edit')}
        </button>
      {/if}
      <button type="button" class="board-btn primary" onclick={openCreateBoard}>+ {t('board.add')}</button>
    </div>
  </header>

  {#if board.error}
    <p class="banner" role="alert">{t('board.unreadable')}: {board.error}</p>
  {/if}
  {#if board.actionError}
    <p class="banner" role="alert">{board.actionError}</p>
  {/if}

  {#if board.view?.config && rulesOpen}
    <section class="rules-panel" aria-label={t('board.rules.title')}>
      <div class="rules-head">
        <h3>{t('board.rules.title')}</h3>
        {#if !editingRule}
          <button type="button" class="board-btn primary" onclick={startNewRule}>+ {t('board.rules.add')}</button>
        {/if}
      </div>

      {#if editingRule}
        <form class="rule-form" onsubmit={submitRule}>
          <label>
            <span>{t('board.rules.event')}</span>
            <select bind:value={ruleEvent} disabled={board.saving}>
              <option value="lane_enter">{t('board.event.lane_enter')}</option>
              <option value="item_created">{t('board.event.item_created')}</option>
              <option value="review_updated">{t('board.event.review_updated')}</option>
              <option value="comment">{t('board.event.comment')}</option>
            </select>
          </label>
          <label>
            <span>{t('board.rules.lane')}</span>
            <select bind:value={ruleLane} disabled={board.saving}>
              <option value="">{t('board.rules.lane.any')}</option>
              {#each lanes as lane (lane.id)}
                <option value={lane.id}>{lane.name || laneName(lane.id)}</option>
              {/each}
            </select>
          </label>
          <label>
            <span>{t('board.rules.agent')}</span>
            <select bind:value={ruleAgent} disabled={board.saving}>
              {#each assignableAgents as ag (ag.id)}
                <option value={ag.id}>{ag.name}</option>
              {/each}
            </select>
          </label>
          <label>
            <span>{t('board.form.name')}</span>
            <input type="text" bind:value={ruleName} disabled={board.saving} placeholder="Optional name" />
          </label>
          <label class="rule-prompt-field">
            <span>{t('board.rules.prompt')}</span>
            <textarea rows="3" bind:value={rulePrompt} required disabled={board.saving}></textarea>
          </label>
          <div class="rule-form-actions">
            <button type="submit" class="board-btn primary" disabled={board.saving || !rulePrompt.trim()}>{t('board.rules.save')}</button>
            <button type="button" class="board-btn" onclick={() => (editingRule = null)} disabled={board.saving}>{t('agents.cancel')}</button>
          </div>
        </form>
      {/if}

      {#if board.rules.length === 0}
        <p class="lane-empty">{t('board.rules.empty')}</p>
      {:else}
        <ul class="rules-list">
          {#each board.rules as rule (rule.id)}
            <li class="rule-row" class:disabled={!rule.enabled}>
              <label class="rule-toggle">
                <input
                  type="checkbox"
                  checked={rule.enabled}
                  disabled={board.saving}
                  onchange={(e) => board.toggleRule(board.selected, rule.id, (e.currentTarget as HTMLInputElement).checked)}
                />
                <span>{rule.name || rule.id}</span>
              </label>
              <span class="chip">{eventLabel(rule.event)}{rule.lane_id ? ` · ${rule.lane_id}` : ''}</span>
              <span class="chip">{agentName(rule.agent_id, names)}</span>
              <span class="rule-prompt-preview">{rule.prompt}</span>
              <div class="rule-row-actions">
                <button type="button" class="board-btn" onclick={() => startEditRule(rule)} disabled={board.saving}>{t('board.edit')}</button>
                <button type="button" class="board-btn danger" onclick={() => board.deleteRule(board.selected, rule.id)} disabled={board.saving}>
                  {t('board.rules.delete')}
                </button>
              </div>
            </li>
          {/each}
        </ul>
      {/if}
    </section>
  {/if}

  {#if boardModal}
    <div class="board-modal-backdrop">
      <form class="board-modal" onsubmit={submitBoard}>
        <h3>{editingExistingBoard ? t('board.edit') : t('board.add')}</h3>
        <label>
          <span>{t('board.form.id')}</span>
          <input type="text" bind:value={draftID} required disabled={editingExistingBoard || board.saving} placeholder="e.g. gitea-app" />
        </label>
        <label>
          <span>{t('board.form.name')}</span>
          <input type="text" bind:value={draftName} required disabled={board.saving} placeholder="e.g. App Repo" />
        </label>
        <label>
          <span>{t('board.form.source')}</span>
          <select bind:value={draftSource} disabled={board.saving}>
            <option value="local">Local</option>
            <option value="markdown">Markdown</option>
            <option value="gitea">Gitea</option>
            <option value="github">GitHub</option>
            <option value="gitlab">GitLab</option>
          </select>
        </label>
        {#if draftSource === 'markdown'}
          <label>
            <span>{t('board.form.path')}</span>
            <input type="text" bind:value={draftPath} required disabled={board.saving} placeholder="/path/to/board.md" />
          </label>
        {/if}
        {#if isRemoteSource}
          <label>
            <span>{t('board.form.base_url')}</span>
            <input type="url" bind:value={draftBaseURL} required={draftSource === 'gitea'} disabled={board.saving} placeholder="https://git.example.com" />
          </label>
          <label>
            <span>{t('board.form.repo')}</span>
            <input type="text" bind:value={draftRepo} required disabled={board.saving} placeholder="owner/repo" />
          </label>
          <label>
            <span>{t('board.form.read_account')}</span>
            <select bind:value={draftReadAccount} required disabled={board.saving}>
              <option value="">--</option>
              {#each board.accounts.filter((a) => a.platform === draftSource) as acc (acc.id)}
                <option value={acc.id}>{acc.name} (@{acc.username})</option>
              {/each}
            </select>
          </label>
        {/if}
        <label>
          <span>{t('board.form.workspace')}</span>
          <input type="text" bind:value={draftWorkspace} disabled={board.saving} placeholder="/path/to/git/repo" />
        </label>
        <label class="checkbox-row">
          <input type="checkbox" bind:checked={draftMentions} disabled={board.saving} />
          <span>{t('board.form.mentions')}</span>
        </label>
        <div class="board-modal-actions">
          <button type="submit" class="board-btn primary" disabled={board.saving}>{t('agents.save')}</button>
          <button type="button" class="board-btn" onclick={() => (boardModal = false)} disabled={board.saving}>{t('agents.cancel')}</button>
          {#if editingExistingBoard}
            <button
              type="button"
              class="board-btn danger"
              disabled={board.saving}
              onclick={async () => {
                if (await board.deleteBoard(draftID)) boardModal = false;
              }}
            >{t('board.delete')}</button>
          {/if}
        </div>
      </form>
    </div>
  {/if}

  {#if board.boards.length === 0 && !board.error}
    <div class="empty">
      <p class="empty-title">{t('board.none.title')}</p>
      <p class="empty-body">{t('board.none.body')}</p>
    </div>
  {:else if !board.view}
    {#if !board.error}
      <p class="board-wait" role="status">{t('board.loading')}</p>
    {/if}
  {:else if items.length === 0}
    <div class="empty">
      <p class="empty-title">{t('board.empty.title')}</p>
      <p class="empty-body">{t('board.empty.body')}</p>
    </div>
  {:else}
    <div class="lanes">
      {#each lanes as lane (lane.id)}
        {@const laneItems = itemsInLane(lane.id)}
        <section class="lane" data-column={lane.id} aria-labelledby={'lane-' + lane.id}>
          <header class="lane-head">
            <span class="lane-dot" aria-hidden="true"></span>
            <h2 id={'lane-' + lane.id}>{lane.name || laneName(lane.id)}</h2>
            <span class="lane-count">{laneItems.length}</span>
          </header>
          {#if laneItems.length === 0}
            <p class="lane-empty">{t('lane.empty')}</p>
          {:else}
            <ul class="cards">
              {#each laneItems as item (item.id)}
                {@const activeSessions = sessionsForItem(item.id).filter((s) => s.active)}
                {@const wt = worktreeForItem(item)}
                <li>
                  <div class="card-wrap">
                    <button
                      type="button"
                      class="card"
                      aria-haspopup="dialog"
                      aria-expanded={board.opened === item.id}
                      onclick={(event) => open(item, event)}
                    >
                      <span class="card-id">{item.key || item.id}</span>
                      <span class="card-title">{item.title}</span>

                      {#each activeSessions as sess (sess.session_id)}
                        <span class="card-work">
                          <span class="led" aria-hidden="true"></span>
                          <span>{agentName(sess.agent_id, names)}{sess.last_active ? ` · ${ago(sess.last_active, board.now)}` : ''}</span>
                        </span>
                      {/each}

                      {#if item.reviews && item.reviews.length > 0}
                        <span class="card-reviews">
                          {#each item.reviews as rev (rev.id)}
                            <span class="review-badge" data-state={rev.state} data-check={rev.check_state || 'unknown'}>
                              PR{rev.number ? `#${rev.number}` : ''} {rev.state}{rev.head_branch ? ` · ${rev.head_branch}` : ''}{rev.check_state ? ` (${rev.check_state})` : ''}
                            </span>
                          {/each}
                        </span>
                      {/if}

                      {#if wt}
                        <span class="card-worktree">⎇ {wt.branch}{wt.protected ? ' 🔒' : ''}</span>
                      {/if}

                      <span class="card-meta" title={item.updated ? exact(item.updated) : ''}>
                        {#if item.updated}
                          <span>{t('card.changed')} {ago(item.updated, board.now)}</span>
                        {/if}
                        {#if item.comments && item.comments.length > 0}
                          <span>{item.comments.length} {t(item.comments.length === 1 ? 'card.note' : 'card.notes')}</span>
                        {/if}
                      </span>
                    </button>
                    {#if item.url}
                      <a class="card-ext" href={item.url} target="_blank" rel="noopener noreferrer" title={t('ticket.external')}>↗</a>
                    {/if}
                  </div>
                </li>
              {/each}
            </ul>
          {/if}
        </section>
      {/each}
    </div>
  {/if}

  {#if board.view?.last_sync}
    <p class="board-foot">
      <span title={exact(board.view.last_sync)}>{t('board.synced')} {ago(board.view.last_sync, board.now)}</span>
    </p>
  {/if}

  {#if board.opened !== null}
    <TicketPanel
      id={board.opened}
      ticket={board.ticket}
      {lanes}
      sessions={sessionsForItem(board.opened)}
      worktree={board.ticket ? worktreeForItem(board.ticket) : null}
      error={board.ticketError}
      now={board.now}
      {names}
      onclose={close}
    />
  {/if}
</section>

<style>
  .board-bar {
    display: flex;
    justify-content: space-between;
    align-items: center;
    gap: 12px;
    flex-wrap: wrap;
    margin-bottom: 12px;
  }

  .board-bar-title {
    display: flex;
    align-items: center;
    gap: 8px;
  }

  .board-bar-title h2 {
    margin: 0;
    font-size: 17px;
  }

  .board-bar-actions {
    display: flex;
    align-items: center;
    gap: 8px;
    flex-wrap: wrap;
  }

  .source-badge {
    padding: 2px 8px;
    font-size: 11px;
    text-transform: uppercase;
    letter-spacing: 0.04em;
    border-radius: 999px;
    background: var(--accent-soft);
    color: var(--accent);
  }

  .board-btn {
    padding: 5px 11px;
    font: inherit;
    font-size: 12.5px;
    color: var(--text);
    background: var(--surface);
    border: 1px solid var(--line);
    border-radius: 7px;
    cursor: pointer;
  }

  .board-btn.primary {
    background: var(--accent-soft);
    border-color: var(--accent-line);
    color: var(--accent);
  }

  .rules-panel {
    margin-bottom: 14px;
    padding: 12px 14px;
    background: var(--surface);
    border: 1px solid var(--line);
    border-radius: 10px;
    display: flex;
    flex-direction: column;
    gap: 10px;
  }

  .rules-head {
    display: flex;
    justify-content: space-between;
    align-items: center;
    gap: 8px;
  }

  .rules-head h3 {
    margin: 0;
    font-size: 14px;
  }

  .rule-form {
    display: grid;
    grid-template-columns: repeat(auto-fit, minmax(170px, 1fr));
    gap: 8px;
    padding: 10px;
    background: var(--bg);
    border: 1px solid var(--line);
    border-radius: 8px;
  }

  .rule-form label {
    display: flex;
    flex-direction: column;
    gap: 3px;
    font-size: 12px;
    color: var(--muted);
  }

  .rule-form input,
  .rule-form select,
  .rule-form textarea {
    padding: 6px 8px;
    font: inherit;
    font-size: 13px;
    color: var(--text);
    background: var(--surface);
    border: 1px solid var(--line);
    border-radius: 6px;
  }

  .rule-prompt-field {
    grid-column: 1 / -1;
  }

  .rule-form-actions {
    grid-column: 1 / -1;
    display: flex;
    gap: 8px;
  }

  .rules-list {
    margin: 0;
    padding: 0;
    list-style: none;
    display: flex;
    flex-direction: column;
    gap: 6px;
  }

  .rule-row {
    display: flex;
    align-items: center;
    gap: 8px;
    flex-wrap: wrap;
    padding: 7px 10px;
    background: var(--bg);
    border: 1px solid var(--line);
    border-radius: 7px;
    font-size: 12.5px;
  }

  .rule-row.disabled {
    opacity: 0.6;
  }

  .rule-toggle {
    display: inline-flex;
    align-items: center;
    gap: 6px;
    font-weight: 500;
  }

  .rule-prompt-preview {
    flex: 1;
    min-width: 140px;
    color: var(--muted);
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }

  .rule-row-actions {
    display: flex;
    gap: 6px;
  }

  .card-wrap {
    position: relative;
  }

  .card-ext {
    position: absolute;
    top: 8px;
    right: 8px;
    font-size: 12px;
    color: var(--muted);
    text-decoration: none;
  }

  .card-reviews {
    display: flex;
    flex-wrap: wrap;
    gap: 4px;
    margin-top: 4px;
  }

  .review-badge,
  .card-worktree {
    font-size: 11px;
    padding: 1px 6px;
    border-radius: 6px;
    background: var(--accent-soft);
    color: var(--text);
  }

  .board-modal-backdrop {
    position: fixed;
    inset: 0;
    background: rgba(0, 0, 0, 0.45);
    display: flex;
    align-items: center;
    justify-content: center;
    z-index: 40;
  }

  .board-modal {
    width: min(480px, 92vw);
    max-height: 90vh;
    overflow-y: auto;
    padding: 18px;
    background: var(--surface);
    border: 1px solid var(--line);
    border-radius: 12px;
    display: flex;
    flex-direction: column;
    gap: 10px;
  }

  .board-modal h3 {
    margin: 0 0 4px;
  }

  .board-modal label {
    display: flex;
    flex-direction: column;
    gap: 3px;
    font-size: 12.5px;
    color: var(--muted);
  }

  .board-modal label.checkbox-row {
    flex-direction: row;
    align-items: center;
    gap: 8px;
    color: var(--text);
  }

  .board-modal input[type='text'],
  .board-modal input[type='url'],
  .board-modal select {
    padding: 7px 9px;
    font: inherit;
    font-size: 13.5px;
    color: var(--text);
    background: var(--bg);
    border: 1px solid var(--line);
    border-radius: 7px;
  }

  .board-modal-actions {
    display: flex;
    gap: 8px;
    margin-top: 6px;
  }
</style>
