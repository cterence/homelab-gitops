// Performance instrumentation for the match transition. Enabled with
// ?debug=1 in the URL or localStorage.toplist_debug = '1'. Logs timed
// marks to the console so the e2e harness can assert on them.

const enabled = typeof location !== 'undefined' &&
  (location.search.includes('debug=1') ||
   localStorage.getItem('toplist_debug') === '1')

let markSeq = 0
const marks = []

export function mark(name, detail = {}) {
  if (!enabled) return
  const m = { seq: ++markSeq, name, t: performance.now(), ...detail }
  marks.push(m)
  console.log(`[toplist:${name}]`, `${m.t.toFixed(1)}ms`, detail)
}

export function marks_() {
  return marks
}

export function clearMarks() {
  marks.length = 0
  markSeq = 0
}

// Measure a network request's size and duration. Wrap around fetch.
export async function timedFetch(url, opts) {
  const start = performance.now()
  const res = await fetch(url, opts)
  const dur = performance.now() - start
  let size = 0
  const len = res.headers.get('content-length')
  if (len) size = parseInt(len, 10)
  mark('fetch', { url: url.replace(/^.*\/api/, '/api'), dur: Math.round(dur), size })
  return res
}

export const debugEnabled = enabled
