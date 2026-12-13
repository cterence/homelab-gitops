<script>
  import { createEventDispatcher, onMount, tick } from 'svelte'
  import { X } from '@lucide/svelte'
  import { api } from './api.js'
  import { statusLabel } from './labels.js'

  const dispatch = createEventDispatcher()

  let lists = []
  let err = ''
  let showCreate = false
  let name = ''
  let source = 'koito'
  let topN = 20
  let poolSel = '100'
  let poolCustom = 50
  let nameEl = null

  onMount(refresh)

  async function refresh() {
    try {
      lists = await api('/api/lists')
    } catch (e) {
      err = e.message
    }
  }

  async function openCreate() {
    err = ''
    showCreate = true
    await tick()
    nameEl?.focus()
  }

  async function create() {
    err = ''
    const poolSize = poolSel === 'custom' ? +poolCustom : +poolSel
    try {
      const res = await api('/api/lists', {
        method: 'POST',
        body: { name, source, top_n: +topN, pool_size: poolSize },
      })
      name = ''
      showCreate = false
      await refresh()
      // land straight in the new list: its pool is the first thing to fill
      const created = lists.find((l) => l.id === res.id)
      if (created) dispatch('open', created)
    } catch (e) {
      err = e.message
    }
  }

  // two-step inline confirmation instead of a native dialog
  let confirmingId = null
  let confirmTimer = null

  async function remove(l) {
    if (confirmingId !== l.id) {
      confirmingId = l.id
      clearTimeout(confirmTimer)
      confirmTimer = setTimeout(() => (confirmingId = null), 4000)

      return
    }

    clearTimeout(confirmTimer)
    confirmingId = null

    try {
      await api(`/api/lists/${l.id}`, { method: 'DELETE' })
      await refresh()
    } catch (e) {
      err = e.message
    }
  }
</script>

<svelte:window on:keydown={(e) => e.key === 'Escape' && (showCreate = false)} />

<div class="wrap stack">
  <div class="heading">
    <h1>Toplists</h1>
    <button class="btn primary" on:click={openCreate}>+ New list</button>
  </div>

  {#if showCreate}
    <div
      class="overlay"
      role="dialog"
      aria-modal="true"
      aria-label="Create list"
      tabindex="-1"
      on:click|self={() => (showCreate = false)}
      on:keydown={(e) => e.key === 'Escape' && (showCreate = false)}
    >
      <form class="card" on:submit|preventDefault={create}>
        <div class="grid">
          <div class="field">
            <label for="name">Name</label>
            <input id="name" bind:this={nameEl} bind:value={name} placeholder="All-time favorites" required />
          </div>
          <div class="field">
            <label for="source">Stats source</label>
            <select id="source" bind:value={source}>
              <option value="koito">Koito</option>
              <option value="lastfm">Last.fm</option>
              <option value="jellyfin">Jellyfin plays</option>
            </select>
          </div>
          <div class="field">
            <label for="topn">List size (top N)</label>
            <input id="topn" type="number" min="1" max="200" bind:value={topN} />
          </div>
          <div class="field">
            <label for="pool">Candidate pool</label>
            <select id="pool" bind:value={poolSel}>
              <option value="32">32 songs</option>
              <option value="64">64 songs</option>
              <option value="100">100 songs</option>
              <option value="128">128 songs</option>
              <option value="256">256 songs</option>
              <option value="custom">Custom…</option>
            </select>
            {#if poolSel === 'custom'}
              <input
                id="poolcustom"
                type="number"
                min="2"
                max="500"
                bind:value={poolCustom}
                placeholder="2–500"
                required
              />
            {/if}
          </div>
        </div>
        {#if err}<p class="error" role="alert">{err}</p>{/if}
        <div class="row">
          <button class="btn primary" type="submit">Create list</button>
          <button class="btn" type="button" on:click={() => (showCreate = false)}>Cancel</button>
        </div>
      </form>
    </div>
  {/if}

  <div class="lists">
    {#each lists as l (l.id)}
      <div class="list">
        <div class="head">
          <button class="open" on:click={() => dispatch('open', l)}>
            <span class="row-top">
              <strong>{l.name}</strong>
              <span class="badge {l.status}">{statusLabel(l.status)}</span>
            </span>
            <span class="muted facts">
              <span>{l.source}</span>
              <span>top <b>{l.top_n}</b></span>
              <span><b>{l.songs}</b> songs</span>
              <span><b>{l.matches}</b> matches</span>
              {#if l.status === 'active'}
                <span><b>{l.stable_streak}/{l.stable_limit}</b> stable</span>
              {/if}
            </span>
          </button>
          <button
            class="btn danger del"
            aria-label={`Delete ${l.name}`}
            on:click={() => remove(l)}
          >
            {#if confirmingId === l.id}Delete?{:else}<X size={18} />{/if}
          </button>
        </div>
      </div>
    {:else}
      <p class="muted">No lists yet. Create one, pull your most-played songs, and start ranking.</p>
    {/each}
  </div>

  {#if err}<p class="error" role="alert">{err}</p>{/if}
</div>

<style>
  .stack {
    display: flex;
    flex-direction: column;
    gap: 20px;
    padding-top: 32px;
    padding-bottom: 64px;
  }
  h1,
  p {
    margin: 0;
  }
  .heading {
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 12px;
  }
  .heading .btn {
    min-height: 44px;
  }
  .overlay {
    position: fixed;
    inset: 0;
    background: rgba(0, 0, 0, 0.55);
    display: flex;
    align-items: center;
    justify-content: center;
    z-index: 20;
    padding: 16px;
  }
  .overlay form {
    width: min(680px, 100%);
  }
  .overlay .row {
    gap: 10px;
  }
  form {
    display: flex;
    flex-direction: column;
    gap: 16px;
  }
  .grid {
    display: grid;
    grid-template-columns: 1fr 1fr 1fr 1fr;
    gap: 14px;
  }
  .row {
    display: flex;
  }
  .lists {
    display: flex;
    flex-direction: column;
  }
  .list {
    display: flex;
    justify-content: space-between;
    align-items: flex-start;
    gap: 8px;
    padding: 14px 16px;
    border-bottom: 1px solid var(--line);
    transition: background 0.15s ease;
  }
  .list:hover {
    background: var(--panel);
  }
  .head {
    flex: 1;
    display: flex;
    justify-content: space-between;
    align-items: center;
    gap: 8px;
  }
  .open {
    flex: 1;
    min-width: 0;
    display: flex;
    flex-direction: column;
    gap: 8px;
    text-align: left;
    cursor: pointer;
  }
  .row-top {
    display: flex;
    align-items: center;
    gap: 8px;
    min-width: 0;
  }
  .row-top strong {
    min-width: 0;
    overflow: hidden;
    text-overflow: ellipsis;
    white-space: nowrap;
  }
  .row-top .badge {
    flex-shrink: 0;
    white-space: nowrap;
  }
  /* a quiet ghost: the 44px target stays, the grey box goes */
  .del {
    flex-shrink: 0;
    min-width: 44px;
    min-height: 44px;
    padding: 0 8px;
    display: inline-flex;
    align-items: center;
    justify-content: center;
    font-size: 13px;
    color: var(--muted);
    background: transparent;
    border-color: transparent;
  }
  .del:hover,
  .del:focus-visible {
    color: #f08c7a;
    background: transparent;
  }
  @media (max-width: 720px) {
    .grid {
      grid-template-columns: 1fr 1fr;
    }
  }
</style>
