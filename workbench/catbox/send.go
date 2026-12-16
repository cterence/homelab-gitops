package main

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// sendSrc is one transfer of a send command: a file on disk, the
// --text body, or stdin ("-" in place of a file).
type sendSrc struct {
	path  string
	body  []byte
	stdin bool
}

// sendSources splits the send command line: the target member, then one
// sendSrc per file — "-" is stdin. With text set, the trailing args are the
// message body instead.
func sendSources(text bool, files []string) []sendSrc {
	if text {
		return []sendSrc{{body: []byte(strings.Join(files, " "))}}
	}

	srcs := make([]sendSrc, len(files))

	for i, f := range files {
		if f == "-" {
			srcs[i] = sendSrc{stdin: true}
		} else {
			srcs[i] = sendSrc{path: f}
		}
	}

	return srcs
}

// textFileName is the delivered name for --text and stdin sends.
func textFileName(t time.Time) string {
	return "text-" + t.Format("20060102-150405") + ".txt"
}

// spoolSend stages body in a temp dir under the delivered name, so
// clientSend ships it like any file. It returns the staged path and
// the body's SHA. Remove the dir after the send.
func spoolSend(body []byte) (string, string, error) {
	dir, err := os.MkdirTemp("", "catbox-send-*")
	if err != nil {
		return "", "", fmt.Errorf("creating spool dir: %w", err)
	}

	path := filepath.Join(dir, textFileName(time.Now()))

	if err := os.WriteFile(path, body, 0o600); err != nil {
		return "", "", fmt.Errorf("writing spool: %w", err)
	}

	sum := sha256.Sum256(body)

	return path, hex.EncodeToString(sum[:]), nil
}

// spoolStdin streams stdin into a temp dir under the delivered name,
// hashing as it copies — the whole stream never sits in RAM and no
// second read is needed for the SHA. Remove the dir after the send.
func spoolStdin(r io.Reader) (string, string, error) {
	dir, err := os.MkdirTemp("", "catbox-send-*")
	if err != nil {
		return "", "", fmt.Errorf("creating spool dir: %w", err)
	}

	path := filepath.Join(dir, textFileName(time.Now()))

	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return "", "", fmt.Errorf("writing spool: %w", err)
	}

	h := sha256.New()

	_, err = io.Copy(io.MultiWriter(f, h), r)

	if cerr := f.Close(); err == nil {
		err = cerr
	}

	if err != nil {
		_ = os.RemoveAll(dir)

		return "", "", fmt.Errorf("writing spool: %w", err)
	}

	return path, hex.EncodeToString(h.Sum(nil)), nil
}
