package traffic

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// EvidenceExchange exposes complete captured bodies only during the callback.
// Each reader is already-open: a descriptor for a spilled blob, an in-memory
// reader otherwise. The descriptor is what keeps the bytes alive once the writer
// lock is dropped, and it is closed again as soon as the callback returns.
type EvidenceExchange struct {
	ID, URL, Method, ContentType string
	TS                           int64
	Status                       int
	ReqHead, RespHead            string
	ReqLen, RespLen              int64
	ReqHash, RespHash            string
	Request, Response            io.Reader
}

// ReadEvidence hands each exchange to consume with the write lock held only for
// the resolve-and-open phase. The lock used to span the whole callback, and the
// callback is where evidence.Store.prepare copies each body to disk (io.Copy +
// fsync + hash): O(body size) synchronous I/O that stalled record() — and so the
// proxy's reply to the client — along with DeleteHost and ImportArchive for as
// long as it ran. A callback that re-entered any of those would also self-
// deadlock on the non-reentrant wmu.
//
// Windows is why the readers are opened rather than re-resolved after the
// unlock. Unix allows unlinking a file another handle still holds open, and the
// previous comment here assumed Windows did too — but os.Remove of an open file
// fails with ERROR_SHARING_VIOLATION on Windows (Go opens with
// FILE_SHARE_READ|FILE_SHARE_WRITE, deliberately no FILE_SHARE_DELETE; verified
// by probe), and renaming the parent directory of an open file fails with
// ERROR_ACCESS_DENIED. Re-resolving after the unlock would therefore race GC's
// os.Remove, so the fd is opened inside the lock, where no deletion can be in
// flight, and stays valid for the whole copy either way. The identity check
// below makes any missed interaction fail closed instead of surfacing as a short
// or half-written body.
func (t *Traffic) ReadEvidence(ctx context.Context, ids []string, consume func(EvidenceExchange) error) error {
	if t == nil {
		return errors.New("流量录制存储不可用")
	}
	for _, id := range ids {
		if err := ctx.Err(); err != nil {
			return err
		}
		e, release, err := t.acquireEvidence(ctx, id)
		if err != nil {
			return fmt.Errorf("流量 %s: %w", id, err)
		}
		// The callback runs unlocked — but not unchecked: a client cancel must
		// stop a long copy just as it stops the id loop above.
		callErr := consume(e)
		release()
		if err := ctx.Err(); err != nil {
			return err
		}
		if callErr != nil {
			return fmt.Errorf("流量 %s: %w", id, callErr)
		}
	}
	return nil
}

// acquireEvidence resolves one exchange and opens everything a caller needs to
// read its bodies after the write lock is released. Every failure path undoes
// what it opened, so a partially resolved exchange never leaks a descriptor.
func (t *Traffic) acquireEvidence(ctx context.Context, id string) (EvidenceExchange, func(), error) {
	noop := func() {}
	t.wmu.Lock()
	defer t.wmu.Unlock()
	// Checked inside the lock: this wait is part of what a cancel must be able
	// to cut short, since record() can hold wmu for the length of a capture.
	if err := ctx.Err(); err != nil {
		return EvidenceExchange{}, noop, err
	}
	e := EvidenceExchange{ID: id}
	var legacy string
	if err := t.db.QueryRow(`SELECT ts,url,method,status,content_type,req_len,resp_len,path FROM exchanges WHERE id=?`, id).
		Scan(&e.TS, &e.URL, &e.Method, &e.Status, &e.ContentType, &e.ReqLen, &e.RespLen, &legacy); err != nil {
		return EvidenceExchange{}, noop, err
	}
	var req, resp []byte
	var reqBlob, respBlob sql.NullString
	err := t.db.QueryRow(`SELECT req_head,req_body,req_blob,resp_head,resp_body,resp_blob FROM exchange_bodies WHERE id=?`, id).
		Scan(&e.ReqHead, &req, &reqBlob, &e.RespHead, &resp, &respBlob)
	if errors.Is(err, sql.ErrNoRows) && legacy != "" {
		if !filepath.IsLocal(legacy) {
			return EvidenceExchange{}, noop, errors.New("旧流量路径无效")
		}
		pol := filepath.Join(t.dir, legacy)
		if err := verifyLegacyBodies(pol); err != nil {
			return EvidenceExchange{}, noop, err
		}
		// Opened under the lock, exactly like the blob descriptors below, so the
		// copy that runs unlocked cannot race a host deletion of this tree.
		r, err := os.Open(filepath.Join(pol, "request.http"))
		if err != nil {
			return EvidenceExchange{}, noop, err
		}
		p, err := os.Open(filepath.Join(pol, "response.http"))
		if err != nil {
			r.Close()
			return EvidenceExchange{}, noop, err
		}
		e.ReqHead, e.Request, err = splitLegacyEvidence(r)
		if err != nil {
			r.Close()
			p.Close()
			return EvidenceExchange{}, noop, err
		}
		e.RespHead, e.Response, err = splitLegacyEvidence(p)
		if err != nil {
			r.Close()
			p.Close()
			return EvidenceExchange{}, noop, err
		}
		return e, func() { r.Close(); p.Close() }, nil
	}
	if err != nil {
		return EvidenceExchange{}, noop, err
	}
	e.Request = bytes.NewReader(req)
	e.Response = bytes.NewReader(resp)
	var opened []*os.File
	fail := func(err error) (EvidenceExchange, func(), error) {
		for _, f := range opened {
			f.Close()
		}
		return EvidenceExchange{}, noop, err
	}
	// Blob contents are immutable and content-addressed, so a descriptor opened
	// here cannot change underneath the caller.
	if reqBlob.Valid && reqBlob.String != "" {
		f, _, err := t.Blob(reqBlob.String)
		if err != nil {
			return fail(err)
		}
		opened = append(opened, f)
		e.Request = f
		e.ReqHash = reqBlob.String
	}
	if respBlob.Valid && respBlob.String != "" {
		f, _, err := t.Blob(respBlob.String)
		if err != nil {
			return fail(err)
		}
		opened = append(opened, f)
		e.Response = f
		e.RespHash = respBlob.String
	}
	return e, func() {
		for _, f := range opened {
			f.Close()
		}
	}, nil
}

// verifyLegacyBodies confirms the legacy .http files are where the index row
// says they are before a descriptor is handed out and read unlocked. For that
// layout it is not enough that the bytes are sized right: the "a descriptor
// outlives the name" assumption does not hold on Windows — a delete under a live
// handle is refused, not deferred — so a mismatch must fail the exchange instead
// of silently copying a substituted or half-written body into the evidence
// store.
func verifyLegacyBodies(dir string) error {
	for _, name := range []string{"request.http", "response.http"} {
		path := filepath.Join(dir, name)
		opened, err := os.Open(path)
		if err != nil {
			return err
		}
		openedInfo, statErr := opened.Stat()
		opened.Close()
		if statErr != nil {
			return statErr
		}
		pathInfo, err := os.Stat(path)
		if err != nil {
			return err
		}
		if !os.SameFile(openedInfo, pathInfo) {
			return fmt.Errorf("旧流量正文 %s 在读取前发生变化", name)
		}
	}
	return nil
}

func splitLegacyEvidence(r io.Reader) (string, io.Reader, error) {
	b := bufio.NewReader(r)
	var head strings.Builder
	for {
		line, err := b.ReadString('\n')
		if line == "\n" || line == "\r\n" {
			return head.String(), b, nil
		}
		head.WriteString(line)
		if head.Len() > 1<<20 {
			return "", nil, errors.New("旧流量报文头过大")
		}
		if errors.Is(err, io.EOF) {
			return head.String(), b, nil
		}
		if err != nil {
			return "", nil, err
		}
	}
}
