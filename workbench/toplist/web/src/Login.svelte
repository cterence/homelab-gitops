<script>
  import { createEventDispatcher, onMount } from 'svelte'
  import { api } from './api.js'

  const dispatch = createEventDispatcher()
  let token = ''
  let err = ''
  let busy = false
  let tokenEl = null

  // focus lands on the only field without the a11y_autofocus antipattern
  onMount(() => tokenEl?.focus())

  async function submit() {
    err = ''
    busy = true
    try {
      await api('/api/login', { method: 'POST', body: { token } })
      dispatch('login')
    } catch (e) {
      err = e.status === 401 ? 'Wrong token' : e.message
    }
    busy = false
  }
</script>

<div class="center">
  <form class="card" on:submit|preventDefault={submit}>
    <h1>Toplist</h1>
    <p class="muted">Rank your favorite songs into a top-N list.</p>
    <div class="field">
      <label for="token">Access token</label>
      <input
        id="token"
        type="password"
        bind:this={tokenEl}
        bind:value={token}
        aria-describedby="token-error"
      />
    </div>
    {#if err}<p class="error" id="token-error" role="alert">{err}</p>{/if}
    <button class="btn primary" type="submit" disabled={busy}>
      {busy ? 'Unlocking…' : 'Unlock'}
    </button>
  </form>
</div>

<style>
  .center {
    min-height: 100%;
    display: grid;
    place-items: center;
  }
  form {
    width: min(360px, calc(100vw - 40px));
    display: flex;
    flex-direction: column;
    gap: 14px;
  }
  h1,
  p {
    margin: 0;
  }
  button {
    width: 100%;
    min-height: 44px;
  }
</style>
