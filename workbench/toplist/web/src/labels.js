// One vocabulary for list status across the lists screen and the list view.
export function statusLabel(status) {
  return { pooling: 'pool', active: 'ranking', done: 'done' }[status] || status
}

// The Jellyfin track number, so untitled tracks of one album stay distinct.
export function trackLabel(song) {
  if (!song?.track) return ''
  const n = String(song.track).padStart(2, '0')

  // track numbers repeat across discs, so a multi-disc album needs its disc
  return song.disc > 1 ? `${song.disc}·${n}` : n
}

// meta joins the parts a row knows and drops the ones it does not, so an
// untitled track cannot print a separator with nothing in front of it.
export function meta(...parts) {
  return parts
    .filter((p) => p !== undefined && p !== null && String(p).trim() !== '')
    .join(' · ')
}
