<script lang="ts">
  import { onMount } from 'svelte';
  import type { AgentSession, BoardItem, Lane, WorktreeState } from '../lib/wire';
  import { markdown } from '../lib/markdown';
  import { t } from '../lib/i18n';
  import { ago, exact } from '../lib/time';
  import { byName, laneName, shortID } from '../lib/boardtext';
  import { agentName } from '../lib/agentkind';

  let {
    id,
    ticket,
    lanes = [],
    sessions = [],
    worktree = null,
    error = '',
    now,
    names = {},
    onclose,
  }: {
    id: string;
    ticket: BoardItem | null;
    lanes?: Lane[];
    sessions?: AgentSession[];
    worktree?: WorktreeState | null;
    error?: string;
    now: number;
    names?: Record<string, string>;
    onclose: () => void;
  } = $props();

  let closer = $state<HTMLButtonElement | null>(null);

  const comments = $derived(ticket?.comments ? [...ticket.comments].reverse() : []);
  const reviews = $derived(ticket?.reviews ?? []);
  const worktreeNote = $derived(sessions.find((s) => !!s.worktree_note)?.worktree_note ?? '');

  function resolveLane(laneID: string): string {
    return lanes.find((l) => l.id === laneID)?.name || laneName(laneID);
  }

  onMount(() => closer?.focus());

  function keydown(event: KeyboardEvent) {
    if (event.key !== 'Escape') return;
    event.preventDefault();
    onclose();
  }
</script>

<svelte:window onkeydown={keydown} />

<div class="ticket" role="dialog" aria-labelledby="ticket-title">
  <header class="ticket-head">
    <p class="ticket-id">
      <span>{ticket?.key || id}</span>
      {#if ticket}
        <span class="chip" data-column={ticket.lane_id}>{resolveLane(ticket.lane_id)}</span>
      {/if}
      {#if ticket?.url}
        <a class="ticket-ext" href={ticket.url} target="_blank" rel="noopener noreferrer">{t('ticket.external')} ↗</a>
      {/if}
    </p>
    <button type="button" class="ticket-close" bind:this={closer} aria-label={t('ticket.close')} onclick={onclose}>
      <span aria-hidden="true">×</span>
    </button>
    <h2 id="ticket-title">{ticket?.title ?? ''}</h2>
    {#if ticket}
      <p class="ticket-meta">
        {#if ticket.created}
          <span title={exact(ticket.created)}>{t('ticket.created')} {ago(ticket.created, now)}</span>
        {/if}
        {#if ticket.updated}
          <span title={exact(ticket.updated)}>{t('card.changed')} {ago(ticket.updated, now)}</span>
        {/if}
      </p>
    {/if}
  </header>

  <div class="ticket-body">
    {#if error}
      <p class="error" role="alert">{error}</p>
    {/if}
    {#if !ticket}
      {#if !error}
        <p class="board-wait" role="status">{t('ticket.loading')}</p>
      {/if}
    {:else}
      {#if ticket.body}
        <section class="ticket-part">
          <h3>{t('ticket.text')}</h3>
          <div class="markdown" use:markdown={ticket.body}></div>
        </section>
      {/if}

      {#if reviews.length > 0}
        <section class="ticket-part">
          <h3>{t('ticket.reviews')}</h3>
          <ul class="runs">
            {#each reviews as rev (rev.id)}
              <li class="run">
                <span class="chip" data-state={rev.state}>{rev.state}</span>
                {#if rev.url}
                  <a href={rev.url} target="_blank" rel="noopener noreferrer">
                    {rev.number ? `#${rev.number} ` : ''}{rev.title} ↗
                  </a>
                {:else}
                  <span>{rev.number ? `#${rev.number} ` : ''}{rev.title}</span>
                {/if}
                {#if rev.head_branch}
                  <span class="run-session">{rev.head_branch}</span>
                {/if}
                {#if rev.check_state}
                  <span class="chip" data-check={rev.check_state}>{rev.check_state}</span>
                {/if}
              </li>
            {/each}
          </ul>
        </section>
      {/if}

      {#if worktree || worktreeNote}
        <section class="ticket-part">
          <h3>{t('ticket.worktree')}</h3>
          {#if worktree}
            <p class="ticket-directory">
              {worktree.branch} · {worktree.path}
              {#if worktree.protected}
                <span class="chip">{worktree.protection_reason || 'protected'}</span>
              {/if}
              {#if worktree.orphaned}
                <span class="chip">orphaned</span>
              {/if}
            </p>
          {:else}
            <p class="ticket-directory">{worktreeNote}</p>
          {/if}
        </section>
      {/if}

      <section class="ticket-part">
        <h3>{t('ticket.sessions')}</h3>
        {#if sessions.length === 0}
          <p class="ticket-none">{t('ticket.nosessions')}</p>
        {:else}
          <ul class="runs">
            {#each sessions as sess (sess.session_id)}
              <li class="run" class:working={!!sess.active}>
                <span class="led" aria-hidden="true"></span>
                <span class="run-agent" data-agent={sess.agent_id}>{agentName(sess.agent_id, names)}</span>
                <span class="run-session" title={sess.session_id}>{shortID(sess.session_id)}</span>
                {#if sess.worktree_note}
                  <span class="chip">{sess.worktree_note}</span>
                {/if}
                {#if sess.last_active}
                  <span class="run-how" title={exact(sess.last_active)}>
                    {sess.active ? t('run.working') : t('run.ended')} · {ago(sess.last_active, now)}
                  </span>
                {/if}
              </li>
            {/each}
          </ul>
        {/if}
      </section>

      <section class="ticket-part">
        <h3>{t('ticket.notes')}</h3>
        {#if comments.length === 0}
          <p class="ticket-none">{t('ticket.nonotes')}</p>
        {:else}
          <ol class="notes">
            {#each comments as note (note.id)}
              <li class="ticket-note" data-by={note.author || 'board'}>
                <p class="note-head">
                  <span class="note-by">{byName(note.author || 'board')}</span>
                  {#if note.created}
                    <span title={exact(note.created)}>{ago(note.created, now)}</span>
                  {/if}
                </p>
                <div class="markdown" use:markdown={note.body}></div>
              </li>
            {/each}
          </ol>
        {/if}
      </section>
    {/if}
  </div>
</div>
