// One vocabulary for list status across the lists screen and the list view.
export function statusLabel(status) {
  return { pooling: 'pool', active: 'ranking', done: 'done' }[status] || status
}
