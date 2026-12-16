package main

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"io"
	"strconv"
	"testing"

	"tailscale.com/types/key"
)

// shaHexOf hashes the plaintext the way a sending command would
// before sealing: the SHA keys the deterministic file secret.
func shaHexOf(b []byte) string {
	sum := sha256.Sum256(b)

	return hex.EncodeToString(sum[:])
}

func TestSealOpenRoundTrip(t *testing.T) {
	sender := key.NewNode()
	recipient := key.NewNode()

	sizes := []int{0, 1, 63, chunkSize - 1, chunkSize, chunkSize + 1, 3*chunkSize + 123}
	for _, size := range sizes {
		t.Run(strconv.Itoa(size), func(t *testing.T) {
			plain := make([]byte, size)
			rand.Read(plain)
			shaHex := shaHexOf(plain)

			var sealed bytes.Buffer

			gotSize, err := sealStream(sender, recipient.Public(), &sealed, bytes.NewReader(plain), shaHex, 0)
			if err != nil {
				t.Fatal(err)
			}

			if gotSize != int64(size) {
				t.Fatalf("plain size = %d, want %d", gotSize, size)
			}

			var out bytes.Buffer

			gotSender, openSize, openSHA, err := openStream(recipient, &sealed, &out, 0, nil)
			if err != nil {
				t.Fatal(err)
			}

			if gotSender != sender.Public() {
				t.Fatalf("sender = %v, want %v", gotSender, sender.Public())
			}

			if openSize != int64(size) {
				t.Fatalf("opened size = %d, want %d", openSize, size)
			}

			if shaHex != openSHA {
				t.Fatalf("sha mismatch: sealed %s opened %s", shaHex, openSHA)
			}

			if !bytes.Equal(out.Bytes(), plain) {
				t.Fatal("content mismatch")
			}
		})
	}
}

// TestSealDeterministic pins the resume invariant: the same
// (sender, file) always seals to the same body ciphertext — the
// header's sealed box re-randomizes per call, but the chunks a
// resumed attempt re-sends must decrypt against the receiver's partial.
func TestSealDeterministic(t *testing.T) {
	sender := key.NewNode()
	recipient := key.NewNode()

	plain := make([]byte, 2*chunkSize+77)
	rand.Read(plain)
	shaHex := shaHexOf(plain)

	var a, b bytes.Buffer
	if _, err := sealStream(sender, recipient.Public(), &a, bytes.NewReader(plain), shaHex, 0); err != nil {
		t.Fatal(err)
	}

	if _, err := sealStream(sender, recipient.Public(), &b, bytes.NewReader(plain), shaHex, 0); err != nil {
		t.Fatal(err)
	}

	if !bytes.Equal(a.Bytes()[headerLen:], b.Bytes()[headerLen:]) {
		t.Fatal("same file sealed twice differs: resume would break")
	}
}

// TestSealBodySharedAcrossRecipients pins the spool's sharing
// premise: the body ciphertext is recipient-independent — only the
// sealed-box header differs per target, so one parked body serves
// every target of the same file.
func TestSealBodySharedAcrossRecipients(t *testing.T) {
	sender := key.NewNode()
	a := key.NewNode()
	b := key.NewNode()

	plain := make([]byte, chunkSize+31)
	shaHex := shaHexOf(plain)

	var sa, sb bytes.Buffer
	if _, err := sealStream(sender, a.Public(), &sa, bytes.NewReader(plain), shaHex, 0); err != nil {
		t.Fatal(err)
	}

	if _, err := sealStream(sender, b.Public(), &sb, bytes.NewReader(plain), shaHex, 0); err != nil {
		t.Fatal(err)
	}

	if !bytes.Equal(sa.Bytes()[headerLen:], sb.Bytes()[headerLen:]) {
		t.Fatal("body ciphertext differs per recipient: sharing is impossible")
	}

	if bytes.Equal(sa.Bytes()[:headerLen], sb.Bytes()[:headerLen]) {
		t.Fatal("headers must differ per recipient")
	}
}

// TestSealResumeRoundTrip simulates a cut transfer: the receiver keeps
// the first k chunks, the sender re-seals from that boundary, and the
// resumed open must produce the whole file with the whole-file SHA.
func TestSealResumeRoundTrip(t *testing.T) {
	sender := key.NewNode()
	recipient := key.NewNode()

	plain := make([]byte, 3*chunkSize+123)
	rand.Read(plain)
	shaHex := shaHexOf(plain)

	// First attempt: full seal, then the receiver cuts after k chunks
	// (the missing terminator is the cut itself).
	var sealed bytes.Buffer
	if _, err := sealStream(sender, recipient.Public(), &sealed, bytes.NewReader(plain), shaHex, 0); err != nil {
		t.Fatal(err)
	}

	k := int64(2)

	var partialBuf bytes.Buffer
	if _, _, _, err := openStream(recipient, io.LimitReader(bytes.NewReader(sealed.Bytes()), headerLen+k*chunkFrameLen), &partialBuf, 0, nil); err != nil {
		if !errors.Is(err, errCorrupt) {
			t.Fatalf("cut open: %v", err)
		}
	}

	if int64(partialBuf.Len()) != k*chunkSize {
		t.Fatalf("partial = %d bytes, want %d", partialBuf.Len(), k*chunkSize)
	}

	// Second attempt: the sender resumes from the receiver's boundary.
	// sealStream takes the reader already positioned at the offset.
	var resumed bytes.Buffer

	rr := bytes.NewReader(plain)
	if _, err := rr.Seek(k*chunkSize, io.SeekStart); err != nil {
		t.Fatal(err)
	}

	if _, err := sealStream(sender, recipient.Public(), &resumed, rr, shaHex, k*chunkSize); err != nil {
		t.Fatal(err)
	}

	// The receiver re-hashes its kept prefix and continues.
	h := sha256.New()
	h.Write(partialBuf.Bytes())

	var out bytes.Buffer

	gotSender, openSize, openSHA, err := openStream(recipient, bytes.NewReader(resumed.Bytes()), &out, k*chunkSize, h)
	if err != nil {
		t.Fatal(err)
	}

	_ = gotSender

	if openSize != int64(len(plain)) {
		t.Fatalf("resumed size = %d, want %d", openSize, len(plain))
	}

	if openSHA != shaHex {
		t.Fatalf("resumed sha = %s, want %s", openSHA, shaHex)
	}

	want := append(append([]byte{}, partialBuf.Bytes()...), out.Bytes()...)
	if !bytes.Equal(want, plain) {
		t.Fatal("resumed content mismatch")
	}
}

func TestOpenStreamRejects(t *testing.T) {
	sender := key.NewNode()
	recipient := key.NewNode()

	seed := func() []byte {
		plain := []byte("hello catbox")

		var sealed bytes.Buffer
		if _, err := sealStream(sender, recipient.Public(), &sealed, bytes.NewReader(plain), shaHexOf(plain), 0); err != nil {
			t.Fatal(err)
		}

		return sealed.Bytes()
	}

	t.Run("wrong recipient", func(t *testing.T) {
		other := key.NewNode()

		var out bytes.Buffer
		if _, _, _, err := openStream(other, bytes.NewReader(seed()), &out, 0, nil); !errors.Is(err, errBadHeader) {
			t.Fatalf("err = %v, want errBadHeader", err)
		}
	})

	t.Run("corrupt chunk", func(t *testing.T) {
		b := seed()
		b[len(b)-6] ^= 0xff // inside the last ciphertext

		var out bytes.Buffer
		if _, _, _, err := openStream(recipient, bytes.NewReader(b), &out, 0, nil); !errors.Is(err, errCorrupt) {
			t.Fatalf("err = %v, want errCorrupt", err)
		}
	})

	t.Run("truncated stream", func(t *testing.T) {
		b := seed()
		b = b[:len(b)-5] // cut before the terminator

		var out bytes.Buffer
		if _, _, _, err := openStream(recipient, bytes.NewReader(b), &out, 0, nil); !errors.Is(err, errCorrupt) {
			t.Fatalf("err = %v, want errCorrupt", err)
		}
	})

	t.Run("truncated header", func(t *testing.T) {
		var out bytes.Buffer
		if _, _, _, err := openStream(recipient, bytes.NewReader([]byte("short")), &out, 0, nil); !errors.Is(err, errCorrupt) {
			t.Fatalf("err = %v, want errCorrupt", err)
		}
	})
}

// TestSealStreamAlwaysMarksFinalChunk: empty files and exact chunk
// multiples end with an empty final chunk carrying the last marker.
// Without it a stash could truncate a file at any chunk boundary and
// append a bare terminator — the stream would decrypt as whole.
func TestSealStreamAlwaysMarksFinalChunk(t *testing.T) {
	sender := key.NewNode()
	recipient := key.NewNode()

	for _, size := range []int{0, chunkSize, 3 * chunkSize} {
		t.Run(strconv.Itoa(size), func(t *testing.T) {
			plain := make([]byte, size)
			rand.Read(plain)
			shaHex := shaHexOf(plain)

			var sealed bytes.Buffer
			if _, err := sealStream(sender, recipient.Public(), &sealed, bytes.NewReader(plain), shaHex, 0); err != nil {
				t.Fatal(err)
			}

			var out bytes.Buffer
			if _, _, _, err := openStream(recipient, bytes.NewReader(sealed.Bytes()), &out, 0, nil); err != nil {
				t.Fatalf("open: %v", err)
			}

			if !bytes.Equal(out.Bytes(), plain) {
				t.Fatal("content mismatch")
			}

			// The attack: cut the stream after the first chunk and
			// append a bare terminator.
			cut := headerLen
			if size > 0 {
				cut += chunkFrameLen
			}

			trunc := append(append([]byte{}, sealed.Bytes()[:cut]...), 0, 0, 0, 0)

			var truncated bytes.Buffer
			if _, _, _, err := openStream(recipient, bytes.NewReader(trunc), &truncated, 0, nil); !errors.Is(err, errCorrupt) {
				t.Fatalf("truncated stream err = %v, want errCorrupt", err)
			}
		})
	}
}

// A chunk arriving after the final marker is corruption, not extra
// data: the receiver must not deliver bytes past the marked end.
func TestOpenStreamRejectsChunkAfterFinal(t *testing.T) {
	sender := key.NewNode()
	recipient := key.NewNode()

	plain := bytes.Repeat([]byte("y"), chunkSize+5)

	var sealed bytes.Buffer
	if _, err := sealStream(sender, recipient.Public(), &sealed, bytes.NewReader(plain), shaHexOf(plain), 0); err != nil {
		t.Fatal(err)
	}

	b := sealed.Bytes()
	tailAt := headerLen + chunkFrameLen             // start of the final chunk's frame
	frameLen := binary.BigEndian.Uint32(b[tailAt:]) // its wire size
	frame := b[tailAt : tailAt+4+int(frameLen)]

	// The final frame twice, then the terminator.
	dup := append(append([]byte{}, b[:tailAt]...), frame...)
	dup = append(dup, frame...)
	dup = append(dup, 0, 0, 0, 0)

	var out bytes.Buffer
	if _, _, _, err := openStream(recipient, bytes.NewReader(dup), &out, 0, nil); !errors.Is(err, errCorrupt) {
		t.Fatalf("chunk after the final marker: err = %v, want errCorrupt", err)
	}
}
