package server

import (
	"archive/zip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/evidence"
	"github.com/Autumn-27/artex/report"
)

// The export used to run to completion for a client that had already gone away,
// writing and then re-reading every body. ctx is the request context: checking it
// between findings and between entries aborts the remaining O(body size) work.
func writeFindingsEvidenceZip(ctx context.Context, out io.Writer, findings []*db.DBFinding, stage string, now time.Time) error {
	zw := zip.NewWriter(out)
	if err := writeFindingsZipEntries(ctx, zw, findings, stage, now); err != nil {
		zw.Close()
		return err
	}
	return zw.Close()
}

// ctxReader stops a copy as soon as the request context is cancelled, so an
// abandoned export is dropped between chunks instead of after the whole body.
type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

// maxExportEvidenceBytes caps how much of ONE side of ONE binding the export
// writes into the archive. The handler builds the whole ZIP synchronously before
// the download response starts, and the row count is unbounded, so a single
// oversized body used to be able to pin a request goroutine (plus temp-disk
// space) for as long as the read took — the same class of work the request ctx
// now bounds, but from data the ctx cannot shrink.
//
// It is enforced here rather than by dropping whole bindings: every `.http` and
// `.bin` entry is still created, with its headers and manifest intact, so the
// archive layout and the bytes below the cap are byte-for-byte what they were.
// Only bodies beyond the cap are truncated, and the truncation is visible.
const maxExportEvidenceBytes = 128 << 20 // 128 MiB per body side

// limitedBodyCopy copies at most maxExportEvidenceBytes from src and reports
// whether the source had more. Keeping the decision inside the copy means the
// existing LimitingReader-free io.Copy call sites stay a single call.
func limitedBodyCopy(dst io.Writer, src io.Reader) (bool, error) {
	n, err := io.Copy(dst, io.LimitReader(src, maxExportEvidenceBytes))
	return n == maxExportEvidenceBytes, err
}

func writeFindingsZipEntries(ctx context.Context, zw *zip.Writer, findings []*db.DBFinding, stage string, now time.Time) error {
	store := evidence.New(nil, nil, stage) // private export copy; not subject to GC
	// De-duplication has to remember EVERY name actually handed to zw.Create, not
	// just the original basenames. report.FindingFilename always appends "_#<id>",
	// so two findings can only collide when they share an id (impossible in one
	// result set today) — but the suffix rule below means that if a base ever did
	// repeat, the third one would compute "base-2.md" again and zip.Writer would
	// silently accept a duplicate entry name, losing one finding from the archive.
	// Tracking generated names makes the scheme collision-free by construction and
	// leaves the common case (base free, base-2 free, …) byte-identical.
	used := map[string]bool{}
	for _, f := range findings {
		if err := ctx.Err(); err != nil {
			return err
		}
		base := report.FindingFilename(f)
		name := base
		for n := 2; used[name]; n++ {
			name = fmt.Sprintf("%s-%d.md", strings.TrimSuffix(base, ".md"), n)
		}
		used[name] = true
		w, err := zw.Create(name)
		if err != nil {
			return err
		}
		if _, err = io.WriteString(w, report.SingleFindingMarkdown(f, now)); err != nil {
			return err
		}
		for _, b := range f.TrafficBindings {
			if err := ctx.Err(); err != nil {
				return err
			}
			prefix := fmt.Sprintf("evidence/%d/%d/", f.ID, b.ID)
			w, err := zw.Create(prefix + "manifest.json")
			if err != nil {
				return err
			}
			if err = json.NewEncoder(w).Encode(b); err != nil {
				return err
			}
			for _, side := range []string{"request", "response"} {
				if err := func() error {
					body, _, err := store.OpenBody(b.Snapshot, side)
					if err != nil {
						return err
					}
					defer body.Close()
					w, err := zw.Create(prefix + side + ".http")
					if err != nil {
						return err
					}
					head := b.Snapshot.ReqHead
					if side == "response" {
						head = b.Snapshot.RespHead
					}
					if _, err = io.WriteString(w, strings.TrimRight(head, "\r\n")+"\n\n"); err != nil {
						return err
					}
					// The zip entries and their bytes are unchanged; only the
					// source is wrapped so cancellation is observed per chunk.
					src := io.Reader(ctxReader{ctx: ctx, r: body})
					truncated, copyErr := limitedBodyCopy(w, src)
					if copyErr != nil {
						return copyErr
					}
					if truncated {
						// Say so in the entry instead of writing a body that
						// looks complete: a `.http` whose Content-Length came
						// from RespHead but whose bytes were cut short is worse
						// than an explicitly partial one.
						if _, err = io.WriteString(w, fmt.Sprintf("\n\n[artex] 正文超过 %d 字节上限，已截断；完整正文见 .bin 同名字段或原始证据存储\n", maxExportEvidenceBytes)); err != nil {
							return err
						}
					}
					if _, err = body.Seek(0, io.SeekStart); err != nil {
						return err
					}
					w, err = zw.Create(prefix + side + ".bin")
					if err != nil {
						return err
					}
					_, err = io.Copy(w, io.LimitReader(src, maxExportEvidenceBytes))
					return err
				}(); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func buildFindingsEvidenceZip(ctx context.Context, path string, findings []*db.DBFinding, stage string, now time.Time) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	writeErr := writeFindingsEvidenceZip(ctx, f, findings, stage, now)
	syncErr := f.Sync()
	closeErr := f.Close()
	if err := errors.Join(writeErr, syncErr, closeErr); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// Re-read every compressed entry to validate the finished ZIP, including CRCs,
	// before the caller starts an HTTP download response.
	archive, err := zip.OpenReader(path)
	if err != nil {
		return err
	}
	defer archive.Close()
	for _, entry := range archive.File {
		if err := ctx.Err(); err != nil {
			return err
		}
		r, err := entry.Open()
		if err != nil {
			return err
		}
		_, readErr := io.Copy(io.Discard, ctxReader{ctx: ctx, r: r})
		if err := errors.Join(readErr, r.Close()); err != nil {
			return err
		}
	}
	return nil
}
