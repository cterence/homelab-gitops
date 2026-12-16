package main

// The stash's spool: sealed blobs and bodies as files, their metadata
// in the store, swept by TTL, capped by total bytes.

import (
	"bufio"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

// spoolMeta is the sidecar describing one parked delivery. Plain is
// the plaintext size for display; Size is the sealed size that
// bounds transfers. Header holds this target's sealed header when
// the entry rides a shared body; nil means the header sits inline in
// the entry's own blob.
type spoolMeta struct {
	ID       string `json:"id"`
	FileName string `json:"fn"`
	SHA      string `json:"sha"`
	From     string `json:"from"`
	Target   string `json:"target"` // member name
	Plain    int64  `json:"plain"`  // plaintext bytes
	Size     int64  `json:"size"`   // sealed bytes
	At       int64  `json:"at"`     // unix seconds
	Header   []byte `json:"hdr,omitempty"`
}

type spool struct {
	dir    string
	log    *slog.Logger
	store  *store
	putMu  sync.Map // partial path → *sync.Mutex: same-content deposits serialize
	active sync.Map // partial path → *depositClaim: the deposit writing it; the newest evicts

	// mu serializes metadata operations: deposit creation in put and
	// attach must never race body reclamation in delete and
	// sweepBodies. It is never held across network streaming.
	mu    sync.Mutex
	holds map[string]int // body path → attaches in flight, guarded by mu
}

// depositClaim registers one deposit on a partial: seq is arrival
// order, so a claim running late cannot evict a newer deposit.
type depositClaim struct {
	seq uint64
	c   io.Closer
}

// claim marks c as the deposit writing this content's partial; the
// next deposit of the same content closes it instead of waiting out
// the partial lock behind a dead stream. seq is arrival order: a
// claim running late never evicts a newer deposit's conn.
func (s *spool) claim(from, shaHex string, plain int64, seq uint64, c io.Closer) {
	if shaHex == "" {
		return
	}

	p := spoolPartialPath(s.dir, from, shaHex, plain)

	for {
		prev, ok := s.active.Load(p)
		if !ok {
			if _, loaded := s.active.LoadOrStore(p, &depositClaim{seq: seq, c: c}); !loaded {
				return
			}

			continue
		}

		e, ok := prev.(*depositClaim)
		if !ok || e.seq >= seq {
			return // arrived earlier: the newest deposit keeps the partial
		}

		if s.active.CompareAndSwap(p, e, &depositClaim{seq: seq, c: c}) {
			_ = e.c.Close()

			return
		}
	}
}

// release forgets a claim; a replaced deposit is a no-op.
func (s *spool) release(from, shaHex string, plain int64, c io.Closer) {
	if shaHex == "" {
		return
	}

	p := spoolPartialPath(s.dir, from, shaHex, plain)

	if prev, ok := s.active.Load(p); ok {
		if e, ok := prev.(*depositClaim); ok && e.c == c {
			s.active.CompareAndDelete(p, prev)
		}
	}
}

// errSpoolFull marks deposits that exceed the spool's remaining byte budget.
var errSpoolFull = errors.New("deposit exceeds the spool's remaining capacity")

// evictPartials removes stale deposit partials — abandoned by their
// sender, no active writer — oldest first, until need bytes are
// reclaimed. The incoming deposit's own resume point (keep) and
// partials being written are never touched; parked items and bodies
// are not eviction material. Returns the bytes reclaimed.
func (s *spool) evictPartials(need int64, keep string) int64 {
	if need <= 0 {
		return 0
	}

	des, err := os.ReadDir(s.dir)
	if err != nil {
		return 0
	}

	type stale struct {
		path string
		size int64
		mod  time.Time
	}

	var cand []stale

	for _, de := range des {
		if !strings.HasPrefix(de.Name(), ".part-b-") {
			continue
		}

		p := filepath.Join(s.dir, de.Name())
		if p == keep {
			continue
		}

		if _, writing := s.active.Load(p); writing {
			continue
		}

		fi, err := de.Info()
		if err != nil {
			continue
		}

		cand = append(cand, stale{p, fi.Size(), fi.ModTime()})
	}

	slices.SortFunc(cand, func(a, b stale) int { return a.mod.Compare(b.mod) })

	var reclaimed int64

	for _, c := range cand {
		if reclaimed >= need {
			break
		}

		if err := os.Remove(c.path); err == nil {
			reclaimed += c.size
		}
	}

	return reclaimed
}

// budgetWriter counts bytes written and refuses writes past max, so a
// sender streaming more than it claimed cannot fill the disk.
type budgetWriter struct {
	w   io.Writer
	n   int64
	max int64
}

func (b *budgetWriter) Write(p []byte) (int, error) {
	if b.n+int64(len(p)) > b.max {
		return 0, fmt.Errorf("%w: %d bytes exceeds budget %d", errSpoolFull, b.n+int64(len(p)), b.max)
	}

	n, err := b.w.Write(p)
	b.n += int64(n)

	return n, err
}

func openSpool(dir string, log *slog.Logger, st *store) (*spool, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("mkdir %s: %w", dir, err)
	}

	return &spool{dir: dir, log: log, store: st, holds: map[string]int{}}, nil
}

func newID() string {
	b := make([]byte, 8)
	rand.Read(b)

	return hex.EncodeToString(b)
}

// validID reports whether id is a well-formed spool id. Wire IDs name
// files on disk: anything else is refused before it reaches a path.
func validID(id string) bool {
	if len(id) != 16 {
		return false
	}

	for _, c := range id {
		if c >= '0' && c <= '9' || c >= 'a' && c <= 'f' {
			continue
		}

		return false
	}

	return true
}

// spoolBodyPath names the body parked for one sender's content: the
// sealed frames without any header, shared by every target the file
// was sent to. Member names are validated lowercase slugs, so they
// are safe in a filename.
func spoolBodyName(from, shaHex string, plain int64) string {
	short := shaHex
	if len(short) > 12 {
		short = short[:12]
	}

	return fmt.Sprintf("b-%s-%s-%d.body", from, short, plain)
}

func spoolBodyPath(dir, from, shaHex string, plain int64) string {
	return filepath.Join(dir, spoolBodyName(from, shaHex, plain))
}

// spoolPartialPath names a deposit partial. The -b marker separates
// it from pre-shared-body partials, whose ciphertext is
// recipient-keyed and must never be resumed into a shared body.
func spoolPartialPath(dir, from, shaHex string, plain int64) string {
	return filepath.Join(dir, fmt.Sprintf(".part-b-%s-%s-%d", from, shaHex[:12], plain))
}

// resumeHave reports the chunk-aligned plaintext prefix already held
// for this content: an interrupted deposit's partial, floored to its
// last whole frame.
func (s *spool) resumeHave(from, shaHex string, plain int64) int64 {
	if shaHex == "" {
		return 0
	}

	fi, err := os.Stat(spoolPartialPath(s.dir, from, shaHex, plain))
	if err != nil {
		return 0
	}

	have := fi.Size() / chunkFrameLen * chunkSize
	if have >= plain {
		return 0 // a partial as big as the file is corrupt: restart
	}

	return have
}

// bodyParked reports whether this sender's body for the content is
// already complete: bodies only appear via an atomic rename of a
// finished partial, so existence means whole.
func (s *spool) bodyParked(from, shaHex string, plain int64) bool {
	if shaHex == "" {
		return false
	}

	_, err := os.Stat(spoolBodyPath(s.dir, from, shaHex, plain))

	return err == nil
}

// put spools one deposit from src (the full sealed stream: frames
// through the zero terminator) and records meta; the returned meta
// carries ID and Size. The recipient-specific header lands in the
// meta; the frames land in the sender's content-keyed body, shared
// with any other target of the same file. maxBytes bounds the sealed
// bytes written, independent of any claimed size. have is the
// caller-advertised resume point (see resumeHave); a failed attempt
// leaves the partial for the retry instead of starting over.
func (s *spool) put(src io.Reader, m spoolMeta, maxBytes, have int64) (spoolMeta, error) {
	m.ID = newID()
	if m.At == 0 {
		m.At = time.Now().Unix()
	}

	if m.SHA == "" {
		tmp, err := os.CreateTemp(s.dir, ".put-*")
		if err != nil {
			return m, fmt.Errorf("spool temp: %w", err)
		}

		defer func() { _ = os.Remove(tmp.Name()) }()

		bw := bufio.NewWriterSize(tmp, 256<<10)

		size, err := relaySealed(&budgetWriter{w: bw, max: maxBytes}, src)
		if err == nil {
			err = bw.Flush()
		}

		if err != nil {
			_ = tmp.Close()

			return m, err
		}

		if err := tmp.Close(); err != nil {
			return m, err
		}

		m.Size = size
		if err := os.Chmod(tmp.Name(), 0o600); err != nil {
			return m, err
		}

		blob := s.blobPath(m.ID)

		s.mu.Lock()

		err = os.Rename(tmp.Name(), blob)
		if err == nil {
			err = s.store.saveDeposit(m)
		}
		s.mu.Unlock()

		if err != nil {
			return m, fmt.Errorf("spooling %s: %w", blob, err)
		}

		return m, nil
	}

	mu, _ := s.putMu.LoadOrStore(spoolPartialPath(s.dir, m.From, m.SHA, m.Plain), &sync.Mutex{})
	locked := mu.(*sync.Mutex)
	locked.Lock()
	defer locked.Unlock()

	f, err := os.OpenFile(spoolPartialPath(s.dir, m.From, m.SHA, m.Plain), os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return m, fmt.Errorf("spool partial: %w", err)
	}

	// The sealed prefix resumes at the advertised chunk: a torn tail
	// is dropped, and a partial that vanished mid-flight fails the
	// deposit rather than corrupting it.
	at := int64(0)
	if have > 0 {
		at = bodyOffset(have / chunkSize)

		fi, err := f.Stat()
		if err != nil || fi.Size() < at {
			_ = f.Close()

			return m, errors.New("deposit partial vanished; retry from zero")
		}
	}

	if err := f.Truncate(at); err != nil {
		_ = f.Close()

		return m, err
	}

	if _, err := f.Seek(at, io.SeekStart); err != nil {
		_ = f.Close()

		return m, err
	}

	// The header is per-target: keep it in the meta, relay the frames.
	hdr := make([]byte, headerLen)
	if _, err := io.ReadFull(src, hdr); err != nil {
		_ = f.Close()

		return m, fmt.Errorf("%w: header cut short", errCorrupt)
	}

	// No buffering here: a retry stats this partial for its resume
	// point while the deposit runs, so relayed frames must land on
	// disk as they are relayed.
	if _, err := relayFrames(&budgetWriter{w: f, max: maxBytes}, src, have); err != nil {
		_ = f.Close()

		return m, err // the partial stays: the retry continues at have
	}

	fi, err := f.Stat()
	if err != nil {
		_ = f.Close()

		return m, err
	}

	m.Header = hdr

	m.Size = headerLen + fi.Size()
	if err := f.Close(); err != nil {
		return m, err
	}

	if err := os.Chmod(f.Name(), 0o600); err != nil {
		return m, err
	}

	body := spoolBodyPath(s.dir, m.From, m.SHA, m.Plain)

	// The rename and the sidecar save are one critical section: a
	// concurrent sweep must not see the body before its sidecar.
	s.mu.Lock()
	if _, err := os.Stat(body); err == nil {
		// Another target's deposit finished first and parked this
		// body: ours is a duplicate, drop it.
		_ = os.Remove(f.Name())
	} else if err := os.Rename(f.Name(), body); err != nil {
		s.mu.Unlock()

		return m, fmt.Errorf("spooling %s: %w", body, err)
	}

	err = s.store.saveDeposit(m)
	s.mu.Unlock()

	return m, err
}

// attach records a delivery over an already-parked body: the sender
// contributes only its header. The body is held until the caller
// persists the sidecar (releaseAttach), so a concurrent delete of the
// last other sidecar cannot reclaim it mid-attach. The meta is
// returned unsaved — the caller persists it only once the sender's
// opSent confirms the stream was well-formed.
func (s *spool) attach(src io.Reader, m spoolMeta) (spoolMeta, error) {
	body := spoolBodyPath(s.dir, m.From, m.SHA, m.Plain)

	s.mu.Lock()

	fi, err := os.Stat(body)
	if err != nil {
		s.mu.Unlock()

		return m, fmt.Errorf("parked body vanished: %w", err)
	}

	s.holds[body]++
	s.mu.Unlock()

	hdr := make([]byte, headerLen)
	if _, err := io.ReadFull(src, hdr); err != nil {
		s.releaseAttach(m)

		return m, fmt.Errorf("%w: header cut short", errCorrupt)
	}

	m.ID = newID()
	if m.At == 0 {
		m.At = time.Now().Unix()
	}

	m.Header = hdr
	m.Size = headerLen + fi.Size()

	return m, nil
}

// releaseAttach drops the hold attach took on the body: the caller
// calls it once the sidecar is saved or the attach failed for good.
func (s *spool) releaseAttach(m spoolMeta) {
	body := spoolBodyPath(s.dir, m.From, m.SHA, m.Plain)

	s.mu.Lock()
	if s.holds[body] > 0 {
		s.holds[body]--
	}
	s.mu.Unlock()
}

func (s *spool) blobPath(id string) string { return filepath.Join(s.dir, id+".blob") }

// items returns all deposit metas, oldest first. A corrupt row is
// reclaimed with its blob, like the old unreadable sidecar was.
func (s *spool) items() ([]spoolMeta, error) {
	rows, err := s.store.depositRows()
	if err != nil {
		return nil, err
	}

	var metas []spoolMeta

	for _, r := range rows {
		m := spoolMeta{}
		if err := json.Unmarshal([]byte(r.meta), &m); err != nil {
			s.log.Warn("unreadable deposit meta, reclaiming", "id", r.id, "err", err)

			s.mu.Lock()
			_ = s.store.deleteDeposit(r.id)
			_ = os.Remove(s.blobPath(r.id))
			s.mu.Unlock()

			continue
		}

		metas = append(metas, m)
	}

	return metas, nil
}

// itemsReadOnly returns all deposit metas without taking s.mu. Corrupt
// rows are skipped (not reclaimed) so the caller can hold s.mu across
// the read and a subsequent directory scan without deadlocking. Used
// by sweep and sweepBodies where the metadata read and the file
// deletion must be atomic against concurrent deposits.
func (s *spool) itemsReadOnly() ([]spoolMeta, error) {
	rows, err := s.store.depositRows()
	if err != nil {
		return nil, err
	}

	var metas []spoolMeta

	for _, r := range rows {
		m := spoolMeta{}
		if err := json.Unmarshal([]byte(r.meta), &m); err != nil {
			s.log.Warn("unreadable deposit meta, skipping", "id", r.id, "err", err)

			continue
		}

		metas = append(metas, m)
	}

	return metas, nil
}

// itemsBySHA returns only deposit metas whose content hash matches
// sha, oldest first. Used by parkedFor and dedup so a duplicate check
// does not decode every row in the queue.
func (s *spool) itemsBySHA(sha string) ([]spoolMeta, error) {
	rows, err := s.store.depositRowsBySHA(sha)
	if err != nil {
		return nil, err
	}

	var metas []spoolMeta

	for _, r := range rows {
		m := spoolMeta{}
		if err := json.Unmarshal([]byte(r.meta), &m); err != nil {
			s.log.Warn("unreadable deposit meta, skipping", "id", r.id, "err", err)

			continue
		}

		metas = append(metas, m)
	}

	return metas, nil
}

// open returns the meta and backing file for id: the shared body for
// headerless entries, the entry's own blob otherwise.
func (s *spool) open(id string) (spoolMeta, *os.File, error) {
	if !validID(id) {
		return spoolMeta{}, nil, fmt.Errorf("spool meta %s: bad id", id)
	}

	m, err := s.store.loadDeposit(id)
	if err != nil {
		return m, nil, fmt.Errorf("spool meta %s: %w", id, err)
	}

	path := s.blobPath(id)
	if m.Header != nil {
		path = spoolBodyPath(s.dir, m.From, m.SHA, m.Plain)
	}

	f, err := os.Open(path)
	if err != nil {
		return m, nil, fmt.Errorf("spool %s: %w", path, err)
	}

	return m, f, nil
}

// delete removes one entry; a missing row is not an error. A shared
// body is reclaimed only when the deleted meta was its last.
func (s *spool) delete(id string) error {
	if !validID(id) {
		return fmt.Errorf("delete %s: bad id", id)
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	m, _ := s.store.loadDeposit(id)

	if err := s.store.deleteDeposit(id); err != nil {
		return err
	}

	if m.Header == nil {
		err := os.Remove(s.blobPath(id))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}

		return nil
	}

	body := spoolBodyPath(s.dir, m.From, m.SHA, m.Plain)
	if s.holds[body] > 0 {
		return nil
	}

	inUse, err := s.store.depositBodyInUse(m.From, m.SHA, m.Plain)
	if err != nil {
		return err
	}

	if inUse {
		return nil
	}

	if err := os.Remove(body); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}

	return nil
}

// usage returns the spool's bytes on disk.
func (s *spool) usage() (int64, error) {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return 0, err
	}

	var total int64

	for _, e := range entries {
		info, err := e.Info()
		if err != nil {
			continue
		}

		total += info.Size()
	}

	return total, nil
}

// sweep deletes deposits older than ttl, then reclaims bodies no
// deposit references — a crash between a body's rename and its meta
// save otherwise leaks the spool's biggest files. The metadata read
// and the deletion happen under the same lock so a deposit that
// completes between the read and the scan is never reclaimed.
func (s *spool) sweep(ttl time.Duration) error {
	cutoff := time.Now().Add(-ttl).Unix()

	s.mu.Lock()

	metas, err := s.itemsReadOnly()
	if err != nil {
		s.mu.Unlock()

		return err
	}

	for _, m := range metas {
		if m.At >= cutoff {
			continue
		}

		_ = s.store.deleteDeposit(m.ID)

		if m.Header == nil {
			_ = os.Remove(s.blobPath(m.ID)) // legacy per-entry blob
		}
	}
	s.mu.Unlock()

	return s.sweepBodies()
}

// sweepBodies removes shared bodies no deposit references and no
// attach holds. The metadata read and the directory scan happen under
// the same lock so a body parked between the read and the scan is
// never reclaimed.
func (s *spool) sweepBodies() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	metas, err := s.itemsReadOnly()
	if err != nil {
		return err
	}

	referenced := make(map[string]bool, len(metas)+len(s.holds))
	for body := range s.holds {
		referenced[filepath.Base(body)] = true
	}

	for _, m := range metas {
		if m.Header != nil {
			referenced[spoolBodyName(m.From, m.SHA, m.Plain)] = true
		}
	}

	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return err
	}

	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".body") || referenced[e.Name()] {
			continue
		}

		_ = os.Remove(filepath.Join(s.dir, e.Name()))
	}

	return nil
}
