<script>
  import { onMount } from 'svelte'
  import { api } from './api.js'
  import Login from './Login.svelte'
  import Settings from './Settings.svelte'
  import Lists from './Lists.svelte'
  import ListView from './ListView.svelte'
  import Match from './Match.svelte'

  let ready = false
  let authed = false
  let view = 'lists'
  let list = null

  onMount(async () => {
    try {
      await api('/api/me')
      authed = true
    } catch {
      authed = false
    }
    ready = true
  })

  function openList(l) {
    list = l
    view = 'list'
  }

  function logout() {
    document.cookie = 'toplist_token=; Max-Age=0; path=/'
    authed = false
  }
</script>

{#if !ready}
  <p class="muted wrap" style="padding-top:48px">Loading…</p>
{:else if !authed}
  <Login on:login={() => (authed = true)} />
{:else if view === 'match' && list}
  <Match {list} on:exit={() => (view = 'list')} on:finished={() => (view = 'list')} />
{:else}
  <nav>
    <div class="wrap inner">
      <button class="brand" on:click={() => (view = 'lists')}>Toplist</button>
      <span>
        <button class="nav-link" class:on={view === 'lists'} on:click={() => (view = 'lists')}>Toplists</button>
        <button class="nav-link" class:on={view === 'settings'} on:click={() => (view = 'settings')}>Settings</button>
        <button class="nav-link" on:click={logout}>Log out</button>
      </span>
    </div>
  </nav>
  {#if view === 'lists'}
    <Lists on:open={(e) => openList(e.detail)} />
  {:else if view === 'list' && list}
    <ListView bind:list on:back={() => (view = 'lists')} on:rank={() => (view = 'match')} />
  {:else}
    <Settings />
  {/if}
{/if}

<style>
  nav {
    border-bottom: 1px solid var(--line);
    background: var(--bg);
    position: sticky;
    top: 0;
    z-index: 10;
  }
  .inner {
    display: flex;
    align-items: center;
    justify-content: space-between;
    height: 56px;
  }
  .brand {
    font-size: 18px;
    font-weight: 700;
    letter-spacing: 0.02em;
  }
  .nav-link {
    color: var(--muted);
    padding: 8px 12px;
    border-radius: 8px;
    transition: color 0.15s ease;
  }
  .nav-link:hover {
    color: var(--ink);
  }
  .nav-link.on {
    color: var(--accent);
  }
  span {
    display: flex;
    gap: 4px;
  }
  @media (max-width: 480px) {
    .brand {
      display: none;
    }
  }
</style>
