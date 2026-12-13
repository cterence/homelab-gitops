// Jellyfin direct play ignores the start offset and sends the whole file; a
// transcode is already cut at the offset and comes back shorter than the song.
// The match screen and the preview both pick between the two, so the rule
// lives here once, with no DOM and no player state.
export function needsSeek({ duration, fullSeconds, startSec, didSeek }) {
  if (didSeek || !startSec) return false

  // an unknown duration means a live transcode the server already offset:
  // seeking again would skip a second time
  if (!Number.isFinite(duration) || duration === 0) return false

  // a stream shorter than the song was cut at the offset already
  return duration >= fullSeconds - 5
}
