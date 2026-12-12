export async function api(path, opts = {}) {
  if (opts.body && typeof opts.body !== 'string') {
    opts.headers = { 'content-type': 'application/json', ...(opts.headers || {}) }
    opts.body = JSON.stringify(opts.body)
  }
  const res = await fetch(path, opts)
  if (res.status === 401 && path !== '/api/login') {
    // the session cookie is gone or was rotated: fall back to the login screen
    dispatchEvent(new Event('toplist:unauthorized'))
  }
  if (!res.ok) {
    const body = await res.json().catch(() => ({}))
    const err = new Error(body.error || res.statusText)
    err.status = res.status
    throw err
  }
  if (res.status === 204) return null
  return res.json()
}
