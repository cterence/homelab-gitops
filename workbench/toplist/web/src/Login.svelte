<script>
  import { createEventDispatcher } from 'svelte'
  import { api } from './api.js'

  const dispatch = createEventDispatcher()
  let token = ''
  let err = ''

  async function submit() {
    err = ''
    try {
      await api('/api/login', { method: 'POST', body: { token } })
      dispatch('login')
    } catch (e) {
      err = e.status === 401 ? 'Wrong token' : e.message
    }
  }
</script>

<div class="center">
  <form class="card" on:submit|preventDefault={submit}>
    <h1>Toplist</h1>
    <p class="muted">Rank your favorite songs into a top-N list.</p>
    <div class="field">
      <label for="token">Access token</label>
      <input id="token" type="password" bind:value={token} autofocus />
    </div>
    <p class="error">{err}</p>
    <button class="btn primary" type="submit">Unlock</button>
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
  }
</style>
