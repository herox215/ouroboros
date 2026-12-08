<script lang="ts">
  import type { Board } from '../lib/board.svelte';
  import type { ForgeAccount, ForgePlatform } from '../lib/wire';
  import { t } from '../lib/i18n';

  let { board }: { board: Board } = $props();

  let adding = $state(false);
  let platform = $state<ForgePlatform>('gitea');
  let name = $state('');
  let baseURL = $state('');
  let token = $state('');

  let renaming = $state<string | null>(null);
  let renameValue = $state('');

  $effect(() => {
    void board.refreshAccounts();
  });

  function startAdd(): void {
    adding = true;
    platform = 'gitea';
    name = '';
    baseURL = '';
    token = '';
  }

  async function submitAdd(event: SubmitEvent): Promise<void> {
    event.preventDefault();
    if (!name.trim() || !token.trim() || board.saving) return;
    const added = await board.addAccount({
      name: name.trim(),
      platform,
      base_url: baseURL.trim() || undefined,
      token: token.trim(),
    });
    if (added) {
      adding = false;
      token = '';
    }
  }

  function startRename(acc: ForgeAccount): void {
    renaming = acc.id;
    renameValue = acc.name;
  }

  async function submitRename(event: SubmitEvent, id: string): Promise<void> {
    event.preventDefault();
    if (!renameValue.trim() || board.saving) return;
    const updated = await board.renameAccount(id, renameValue.trim());
    if (updated) renaming = null;
  }

  async function remove(id: string): Promise<void> {
    if (board.saving) return;
    await board.removeAccount(id);
  }
</script>

<section class="accounts-panel" aria-label={t('accounts.title')}>
  <div class="accounts-head">
    <div>
      <h3>{t('accounts.title')}</h3>
      <p class="prefs-hint">{t('accounts.hint')}</p>
    </div>
    {#if !adding}
      <button type="button" class="prefs-button primary" onclick={startAdd}>{t('accounts.add')}</button>
    {/if}
  </div>

  {#if board.actionError}
    <p class="prefs-error" role="alert">{board.actionError}</p>
  {/if}

  {#if adding}
    <form class="account-form" onsubmit={submitAdd}>
      <label class="account-field">
        <span>{t('accounts.platform')}</span>
        <select bind:value={platform} disabled={board.saving}>
          <option value="gitea">Gitea</option>
          <option value="github">GitHub</option>
          <option value="gitlab">GitLab</option>
        </select>
      </label>
      <label class="account-field">
        <span>{t('accounts.name')}</span>
        <input type="text" bind:value={name} required disabled={board.saving} placeholder="e.g. Work Gitea" />
      </label>
      <label class="account-field">
        <span>{t('accounts.base_url')}</span>
        <input
          type="url"
          bind:value={baseURL}
          required={platform === 'gitea'}
          disabled={board.saving}
          placeholder={platform === 'github' ? 'https://api.github.com' : platform === 'gitlab' ? 'https://gitlab.com' : 'https://git.example.com'}
        />
      </label>
      <label class="account-field">
        <span>{t('accounts.token')}</span>
        <input type="password" bind:value={token} required disabled={board.saving} autocomplete="new-password" />
      </label>
      <div class="account-actions">
        <button type="submit" class="prefs-button primary" disabled={board.saving || !name.trim() || !token.trim()}>
          {board.saving ? t('agents.saving') : t('accounts.add')}
        </button>
        <button type="button" class="prefs-button" onclick={() => (adding = false)} disabled={board.saving}>
          {t('agents.cancel')}
        </button>
      </div>
    </form>
  {/if}

  {#if board.accounts.length === 0}
    <p class="prefs-hint">{t('accounts.empty')}</p>
  {:else}
    <ul class="account-list">
      {#each board.accounts as acc (acc.id)}
        <li class="account-card">
          {#if renaming === acc.id}
            <form class="account-rename" onsubmit={(e) => submitRename(e, acc.id)}>
              <input type="text" bind:value={renameValue} disabled={board.saving} />
              <button type="submit" class="prefs-button primary" disabled={board.saving || !renameValue.trim()}>{t('agents.save')}</button>
              <button type="button" class="prefs-button" onclick={() => (renaming = null)} disabled={board.saving}>{t('agents.cancel')}</button>
            </form>
          {:else}
            <div class="account-info">
              <div class="account-title">
                <strong>{acc.name}</strong>
                <span class="badge">{acc.platform}</span>
                <span class="account-handle">@{acc.username}</span>
              </div>
              <p class="account-url">{acc.base_url}</p>
            </div>
            <div class="account-actions">
              <button type="button" class="prefs-button" onclick={() => startRename(acc)} disabled={board.saving}>{t('accounts.rename')}</button>
              <button type="button" class="prefs-button danger" onclick={() => remove(acc.id)} disabled={board.saving}>{t('accounts.remove')}</button>
            </div>
          {/if}
        </li>
      {/each}
    </ul>
  {/if}
</section>

<style>
  .accounts-panel {
    display: flex;
    flex-direction: column;
    gap: 12px;
  }

  .accounts-head {
    display: flex;
    justify-content: space-between;
    align-items: flex-start;
    gap: 12px;
  }

  .accounts-head h3 {
    margin: 0 0 4px;
    font-size: 15px;
  }

  .account-form {
    display: grid;
    grid-template-columns: repeat(auto-fit, minmax(210px, 1fr));
    gap: 10px;
    padding: 14px;
    background: var(--surface);
    border: 1px solid var(--line);
    border-radius: 10px;
  }

  .account-field {
    display: flex;
    flex-direction: column;
    gap: 4px;
    font-size: 12.5px;
    color: var(--muted);
  }

  .account-field input,
  .account-field select {
    padding: 7px 10px;
    font: inherit;
    font-size: 13.5px;
    color: var(--text);
    background: var(--bg);
    border: 1px solid var(--line);
    border-radius: 7px;
  }

  .account-list {
    display: flex;
    flex-direction: column;
    gap: 8px;
    margin: 0;
    padding: 0;
    list-style: none;
  }

  .account-card {
    display: flex;
    justify-content: space-between;
    align-items: center;
    gap: 12px;
    padding: 12px 14px;
    background: var(--surface);
    border: 1px solid var(--line);
    border-radius: 10px;
  }

  .account-title {
    display: flex;
    align-items: center;
    gap: 8px;
    flex-wrap: wrap;
  }

  .account-handle {
    font-size: 13px;
    color: var(--muted);
  }

  .account-url {
    margin: 3px 0 0;
    font-size: 12px;
    color: var(--muted);
  }

  .badge {
    padding: 1px 7px;
    font-size: 11px;
    text-transform: uppercase;
    letter-spacing: 0.04em;
    border-radius: 999px;
    background: var(--accent-soft);
    color: var(--accent);
  }

  .account-actions,
  .account-rename {
    display: flex;
    align-items: center;
    gap: 8px;
  }
</style>
