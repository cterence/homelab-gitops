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
  let routeSeq = 0

  onMount(async () => {
    try {
      await api('/api/me')
      authed = true
    } catch {
      authed = false
    }
    addEventListener('hashchange', route)
    addEventListener('toplist:unauthorized', onUnauthorized)
    await route()
    ready = true
  })

  function onUnauthorized() {
    authed = false
    list = null
  }

  // hash routes: #/ , #/settings , #/list/<id> , #/list/<id>/match
  function go(hash) {
    if (location.hash === hash) {
      route()

      return
    }
    location.hash = hash
  }

  async function route() {
    if (!authed) return
    const seq = ++routeSeq

    const parts = location.hash.replace(/^#\/?/, '').split('/').filter(Boolean)
    if (parts[0] === 'settings') {
      view = 'settings'

      return
    }
    if (parts[0] === 'list' && parts[1]) {
      const id = parseInt(parts[1], 10)
      if (!list || list.id !== id) {
        try {
          const lists = await api('/api/lists')
          if (seq !== routeSeq) return
          list = lists.find((l) => l.id === id) || null
        } catch {
          list = null
        }
      }
      view = list ? (parts[2] === 'match' ? 'match' : 'list') : 'lists'

      return
    }
    view = 'lists'
  }

  function openList(l) {
    list = l
    go('#/list/' + l.id)
  }

  function loggedIn() {
    authed = true
    route()
  }

  async function logout() {
    // the session cookie is HttpOnly: only the server can expire it
    try {
      await api('/api/logout', { method: 'POST' })
    } catch {
      // already signed out server side; drop the local state anyway
    }
    authed = false
    go('#/')
  }
</script>

{#if !ready}
  <p class="muted wrap" style="padding-top:48px">Loading…</p>
{:else if !authed}
  <Login on:login={loggedIn} />
{:else if view === 'match' && list}
  <Match {list} on:exit={() => go('#/list/' + list.id)} on:finished={() => go('#/list/' + list.id)} />
{:else}
  <nav>
    <div class="wrap inner">
      <button class="brand" on:click={() => go('#/')}>Toplist</button>
      <span>
        <button class="nav-link" class:on={view === 'settings'} on:click={() => go('#/settings')}>Settings</button>
        <button class="nav-link" on:click={logout}>Log out</button>
      </span>
    </div>
  </nav>
  {#if view === 'lists'}
    <Lists
      on:open={(e) => openList(e.detail)}
      on:rank={(e) => { list = e.detail; go('#/list/' + e.detail.id + '/match') }}
    />
  {:else if view === 'list' && list}
    <ListView bind:list on:back={() => go('#/')} on:rank={() => go('#/list/' + list.id + '/match')} />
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
    font-weight: 600;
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
    color: var(--ink);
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
