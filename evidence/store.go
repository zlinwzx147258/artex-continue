// Package evidence preserves finding evidence independently of disposable traffic.
package evidence

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/panicsafe"
	"github.com/Autumn-27/artex/traffic"
)

type Store struct {
	DB      *db.DB
	Traffic *traffic.Traffic
	Dir     string
}

func New(pg *db.DB, tr *traffic.Traffic, dir string) *Store {
	return &Store{DB: pg, Traffic: tr, Dir: dir}
}

func hashPath(dir, hash string) (string, error) {
	if len(hash) != 64 {
		return "", errors.New("invalid evidence hash")
	}
	if _, err := hex.DecodeString(hash); err != nil || strings.ToLower(hash) != hash {
		return "", errors.New("invalid evidence hash")
	}
	return filepath.Join(dir, "blobs", hash[:2], hash+".bin"), nil
}

func verifyFile(path, hash string, length int64) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return err
	}
	if n != length || hex.EncodeToString(h.Sum(nil)) != hash {
		return fmt.Errorf("证据正文校验失败: %s", hash)
	}
	return nil
}

// syncDir fsyncs a directory so a rename into it survives a crash. It is only
// ever passed a directory handle, which is meaningful on Unix only: Windows
// answers ERROR_ACCESS_DENIED ("Access is denied.") for ANY directory handle
// because the OS exposes no directory fsync at all, so the call is skipped
// there instead of failing a write whose bytes are already durable — NTFS
// journals the metadata operation itself. Only this directory case is skipped;
// every file fsync in this package is kept, so a real I/O error (full disk, bad
// sector) still surfaces on every platform.
func syncDir(d *os.File) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	return d.Sync()
}

// writeBodyAt streams one body from an already-resolved source into the
// content-addressed store. The copy is O(body size) — read, hash, fsync — so
// callers must not hold a global lock across it, and it is checked against ctx
// so an abandoned capture stops instead of writing the rest of a large body.
func (s *Store) writeBodyAt(ctx context.Context, r io.Reader, expectedLength int64, expectedHash string) (hash string, err error) {
	stage := filepath.Join(s.Dir, ".staging")
	if err = os.MkdirAll(stage, 0o700); err != nil {
		return
	}
	f, err := os.CreateTemp(stage, "body-")
	if err != nil {
		return "", err
	}
	defer func() { f.Close(); os.Remove(f.Name()) }()
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, h), abortableReader{ctx: ctx, r: r})
	if err != nil {
		return "", err
	}
	hash = hex.EncodeToString(h.Sum(nil))
	if n != expectedLength {
		return "", fmt.Errorf("正文不完整: 预期 %d 字节，读取 %d 字节", expectedLength, n)
	}
	if expectedHash != "" && expectedHash != hash {
		return "", errors.New("原始流量正文哈希不匹配")
	}
	// f is the staged body file, not a directory: keep the fsync on every
	// platform, it is what makes the bytes durable before the rename below.
	if err = f.Sync(); err != nil {
		return "", err
	}
	if err = f.Close(); err != nil {
		return "", err
	}
	// Installing the staged file is a same-directory rename, so it cannot stall
	// on I/O the way the copy above can; cancellation is checked around it rather
	// than inside it.
	path, err := hashPath(s.Dir, hash)
	if err != nil {
		return "", err
	}
	// The install is serialized per content shard. writeBodyAt no longer runs
	// under the evidence advisory lock, so two callers binding the same capture
	// can reach this section together; without serialization both would try to
	// replace one final path, and on Windows replacing a path another handle
	// holds open is refused rather than deferred (ERROR_ACCESS_DENIED). The data
	// copy above stays fully parallel — only this short install is serialized.
	install := blobInstallLock(hash)
	install.Lock()
	defer install.Unlock()
	if _, err = os.Stat(path); err == nil {
		if err = verifyFile(path, hash, n); err != nil {
			return "", err
		}
		// Refresh the grace period for a restored but not-yet-committed body.
		now := time.Now()
		return hash, os.Chtimes(path, now, now)
	} else if !os.IsNotExist(err) {
		return "", err
	}
	if err = os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return "", err
	}
	if err = os.Rename(f.Name(), path); err != nil {
		// Several findings can reference one capture, and the copy is no longer
		// serialized by a global lock, so two writers of the same content can
		// reach this install together. It is a same-directory atomic rename, so
		// only one can win — and on Windows the loser can fail outright with
		// ERROR_ACCESS_DENIED, because replacing a path another handle holds open
		// is refused rather than deferred. The bytes are identical by
		// construction, so accept the winner's file instead of failing a write
		// that is already durable.
		if waitForBody(path, hash, n) == nil {
			now := time.Now()
			return hash, os.Chtimes(path, now, now)
		}
		return "", err
	}
	d, err := os.Open(filepath.Dir(path))
	if err != nil {
		return "", err
	}
	defer d.Close()
	return hash, syncDir(d)
}

// waitForBody reports whether path already holds exactly this body, waiting
// briefly for a concurrent writer of the same content to finish installing it.
// Only reached after a failed install, and it hashes the file at most once
// because an install is atomic: the path either exists complete or not at all.
func waitForBody(path, hash string, length int64) error {
	var last error
	for attempt := 0; attempt < 200; attempt++ {
		if _, err := os.Stat(path); err == nil {
			if last = verifyFile(path, hash, length); last == nil {
				return nil
			}
		} else {
			last = err
		}
		time.Sleep(5 * time.Millisecond)
	}
	return last
}

// abortableReader makes a long body copy respond to cancellation between reads.
// The reads themselves are unbuffered and at most one io.Copy buffer deep, so
// the check is frequent enough for a client cancel without costing throughput.
type abortableReader struct {
	ctx context.Context
	r   io.Reader
}

func (a abortableReader) Read(p []byte) (int, error) {
	if err := a.ctx.Err(); err != nil {
		return 0, err
	}
	return a.r.Read(p)
}

// installShards bounds the per-content install locks. A fixed array keeps the
// mutex memory constant however many distinct bodies a long-running server
// writes, and a collision merely serializes two unrelated installs.
//
// A global lock would put back exactly the contention this file just removed;
// sharding by content only ever serializes callers writing the identical bytes.
const installShards = 64

var installLocks [installShards]sync.Mutex

func blobInstallLock(hash string) *sync.Mutex {
	idx := 0
	for i := 0; i < len(hash) && i < 8; i++ {
		idx = idx*31 + int(hash[i])
	}
	if idx < 0 {
		idx = -idx
	}
	return &installLocks[idx%installShards]
}

// dirRestoreGate coordinates active snapshot restores (WithInstalledSnapshots)
// against Collect for a given evidence directory without holding an idle
// PostgreSQL transaction across slow disk/archive I/O. Keyed by canonicalized
// directory path because callers like Server.evidenceStore() instantiate fresh
// *Store wrappers per operation.
var (
	dirGatesMu sync.Mutex
	dirGates   = map[string]*dirRestoreGate{}
)

type dirRestoreGate struct {
	mu      sync.Mutex
	readers int
	writer  bool
	changed chan struct{}
	refs    int // guarded by dirGatesMu
}

func dirGateKey(dir string) string {
	clean := filepath.Clean(dir)
	if abs, err := filepath.Abs(clean); err == nil {
		clean = abs
	}
	if runtime.GOOS == "windows" {
		clean = strings.ToLower(clean)
	}
	return clean
}

func acquireDirGate(dir string) *dirRestoreGate {
	key := dirGateKey(dir)
	dirGatesMu.Lock()
	g, ok := dirGates[key]
	if !ok {
		g = &dirRestoreGate{changed: make(chan struct{})}
		dirGates[key] = g
	}
	g.refs++
	dirGatesMu.Unlock()
	return g
}

func releaseDirGateRef(dir string, g *dirRestoreGate) {
	key := dirGateKey(dir)
	dirGatesMu.Lock()
	g.refs--
	if g.refs == 0 && dirGates[key] == g {
		delete(dirGates, key)
	}
	dirGatesMu.Unlock()
}

func (g *dirRestoreGate) notifyLocked() {
	close(g.changed)
	g.changed = make(chan struct{})
}

func (g *dirRestoreGate) lockRestore(ctx context.Context) error {
	for {
		g.mu.Lock()
		if !g.writer {
			if err := ctx.Err(); err != nil {
				g.mu.Unlock()
				return err
			}
			g.readers++
			g.mu.Unlock()
			return nil
		}
		ch := g.changed
		g.mu.Unlock()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ch:
		}
	}
}

func (g *dirRestoreGate) unlockRestore() {
	g.mu.Lock()
	g.readers--
	g.notifyLocked()
	g.mu.Unlock()
}

func (g *dirRestoreGate) lockCollect(ctx context.Context) error {
	for {
		g.mu.Lock()
		if !g.writer && g.readers == 0 {
			if err := ctx.Err(); err != nil {
				g.mu.Unlock()
				return err
			}
			g.writer = true
			g.mu.Unlock()
			return nil
		}
		ch := g.changed
		g.mu.Unlock()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ch:
		}
	}
}

func (g *dirRestoreGate) unlockCollect() {
	g.mu.Lock()
	g.writer = false
	g.notifyLocked()
	g.mu.Unlock()
}

// A new body becomes visible only after a durable write. Failed SQL commits may
// leave unreferenced files; GC reaps those after a full day's grace period.
func (s *Store) writeBody(r io.Reader, expectedLength int64, expectedHash string) (hash string, err error) {
	return s.writeBodyAt(context.Background(), r, expectedLength, expectedHash)
}

// StageFindingsExport freezes bindings/report versions and makes private body
// copies before the HTTP response is started. The caller owns and removes dest.
func (s *Store) StageFindingsExport(ctx context.Context, findings []*db.DBFinding, dest string, copyBodies bool) error {
	// The body copies are deferred to a closure and run after the transaction
	// below commits, so the frozen metadata and the copied bytes are not held
	// under the same process-wide lock.
	var copyAfterTx func() error
	if err := s.DB.WithEvidenceTx(ctx, func(tx *sql.Tx) error {
		var snapshots []db.TrafficEvidenceSnapshot
		for _, f := range findings {
			list, err := db.FindingTrafficTx(tx, f.ID)
			if err != nil {
				return err
			}
			f.TrafficBindings = list.Bindings
			f.TrafficCount = len(list.Bindings)
			f.EvidenceVersion = list.Version
			f.ReportEvidenceVersion = list.ReportVersion
			if err = tx.QueryRow(`SELECT report FROM findings WHERE id=$1`, f.ID).Scan(&f.Report); err != nil {
				return err
			}
			for _, b := range list.Bindings {
				snapshots = append(snapshots, b.Snapshot)
			}
		}
		if copyBodies {
			// Copied after the transaction, not inside it: the metadata above is
			// what the export has to freeze, while the bodies are immutable and
			// content-addressed, so streaming them outside the process-wide
			// evidence lock costs no consistency and stops the lock being held
			// for the length of the whole export.
			copyAfterTx = func() error { return s.copySnapshotsUnlocked(ctx, snapshots, dest) }
			return nil
		}
		return nil
	}); err != nil {
		return err
	}
	if copyAfterTx != nil {
		return copyAfterTx()
	}
	return nil
}

// prepare copies the referenced traffic bodies into the evidence store. The
// copies are O(body size) synchronous I/O (read + fsync + SHA-256) and must not
// run inside any global lock: on the traffic side because a slow body would
// stall every capture, and on the evidence side because WithEvidenceTx holds the
// process-wide evidence advisory lock. Traffic.ReadEvidence resolves and opens
// each body under its lock and hands the callback descriptors that stay valid
// afterwards, so the copying happens here, unlocked.
func (s *Store) prepare(ctx context.Context, refs []db.TrafficRef) ([]db.PreparedTrafficEvidence, error) {
	refs, err := db.NormalizeTrafficRefs(refs)
	if err != nil {
		return nil, err
	}
	out := make([]db.PreparedTrafficEvidence, 0, len(refs))
	if len(refs) == 0 {
		return out, nil
	}
	ids := make([]string, len(refs))
	byID := map[string]db.TrafficRef{}
	for i, ref := range refs {
		ids[i] = ref.TrafficID
		byID[ref.TrafficID] = ref
	}
	err = s.Traffic.ReadEvidence(ctx, ids, func(e traffic.EvidenceExchange) error {
		rh, err := s.writeBodyAt(ctx, e.Request, e.ReqLen, e.ReqHash)
		if err != nil {
			return err
		}
		ph, err := s.writeBodyAt(ctx, e.Response, e.RespLen, e.RespHash)
		if err != nil {
			return err
		}
		v := db.TrafficEvidenceSnapshot{SourceTrafficID: e.ID, CapturedAt: e.TS, URL: e.URL, Method: e.Method, Status: e.Status, ContentType: e.ContentType,
			ReqHead: e.ReqHead, RespHead: e.RespHead, ReqHash: rh, RespHash: ph, ReqLen: e.ReqLen, RespLen: e.RespLen}
		// Raw wire bytes: normalize once here so the ID, the stored row and every
		// downstream consumer (archive, API responses) all see the same text.
		v = v.Normalize()
		v.ID = db.TrafficSnapshotID(v)
		out = append(out, db.PreparedTrafficEvidence{Ref: byID[e.ID], Snapshot: v})
		return nil
	})
	return out, err
}

func (s *Store) Record(ctx context.Context, in db.RecordFindingInput, refs []db.TrafficRef) (out *db.RecordedFinding, err error) {
	prepared, err := s.prepare(ctx, refs)
	if err != nil {
		return nil, err
	}
	err = s.DB.WithEvidenceTx(ctx, func(tx *sql.Tx) error {
		if err := db.LockTaskEvidenceTx(tx, in.TaskID); err != nil {
			return err
		}
		var e error
		out, e = db.RecordFindingTx(ctx, tx, in, prepared)
		return e
	})
	return
}

func (s *Store) Bind(ctx context.Context, findingID int64, refs []db.TrafficRef) (out *db.FindingTraffic, err error) {
	prepared, err := s.prepare(ctx, refs)
	if err != nil {
		return nil, err
	}
	err = s.DB.WithEvidenceTx(ctx, func(tx *sql.Tx) error {
		if err := db.LockFindingEvidenceTx(tx, findingID, nil); err != nil {
			return err
		}
		if err := db.AddFindingTrafficTx(tx, findingID, prepared); err != nil {
			return err
		}
		out, err = db.FindingTrafficTx(tx, findingID)
		return err
	})
	return
}

func (s *Store) WithBinding(ctx context.Context, findingID, bindingID int64, fn func(db.FindingTrafficBinding) error) error {
	return s.DB.WithEvidenceTx(ctx, func(tx *sql.Tx) error {
		list, err := db.FindingTrafficTx(tx, findingID)
		if err != nil {
			return err
		}
		for _, b := range list.Bindings {
			if b.ID == bindingID {
				return fn(b)
			}
		}
		return db.ErrEvidenceNotFound
	})
}

// Binding resolves one binding's metadata under the evidence lock and releases
// the lock before returning. Callers that then stream a body to a client must
// use this instead of WithBinding: verifyFile+io.Copy is O(body size), so a
// large download (or a slow client) holding WithEvidenceTx would block every
// evidence write process-wide. Reading the blob afterwards is safe — blobs are
// content-addressed and GC only reaps unreferenced files after a 24h grace
// period, and an already-open fd survives an unlink regardless.
func (s *Store) Binding(ctx context.Context, findingID, bindingID int64) (db.FindingTrafficBinding, error) {
	var out db.FindingTrafficBinding
	err := s.WithBinding(ctx, findingID, bindingID, func(b db.FindingTrafficBinding) error {
		out = b
		return nil
	})
	return out, err
}

// OpenBody may be called without holding the evidence lock; see Binding.
func (s *Store) OpenBody(snapshot db.TrafficEvidenceSnapshot, side string) (*os.File, int64, error) {
	hash, length := snapshot.ReqHash, snapshot.ReqLen
	if side == "response" {
		hash, length = snapshot.RespHash, snapshot.RespLen
	} else if side != "request" {
		return nil, 0, errors.New("side 必须为 request 或 response")
	}
	path, err := hashPath(s.Dir, hash)
	if err != nil {
		return nil, 0, err
	}
	if err = verifyFile(path, hash, length); err != nil {
		return nil, 0, err
	}
	f, err := os.Open(path)
	return f, length, err
}

// CopySnapshots is used by both report downloads and portable task archives.
// The destination owns real copies, never links into either disposable store.
func (s *Store) CopySnapshots(ctx context.Context, snapshots []db.TrafficEvidenceSnapshot, dest string) error {
	return s.copySnapshotsUnlocked(ctx, snapshots, dest)
}

// copySnapshotsUnlocked copies every body and verifies each one. Deliberately
// outside WithEvidenceTx: the copies are O(total body size) synchronous I/O, so
// holding the process-wide evidence advisory lock across them stalled every
// other evidence write and the GC sweep until the last byte landed. Blobs are
// content-addressed and immutable, and GC reaps an unreferenced one only after a
// 24h grace period, so a copy made outside the lock still reads exactly the
// bytes the snapshot metadata names.
func (s *Store) copySnapshotsUnlocked(ctx context.Context, snapshots []db.TrafficEvidenceSnapshot, dest string) error {
	for _, v := range snapshots {
		if err := ctx.Err(); err != nil {
			return err
		}
		for _, side := range []string{"request", "response"} {
			// Checked per body, not per snapshot: a full snapshot in a large
			// export is many bodies, and a cancelled client must stop the copy
			// rather than drain the whole list first.
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := func() error {
				f, length, err := s.OpenBody(v, side)
				if err != nil {
					return err
				}
				defer f.Close()
				hash := v.ReqHash
				if side == "response" {
					hash = v.RespHash
				}
				target, err := hashPath(dest, hash)
				if err != nil {
					return err
				}
				if err = os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
					return err
				}
				out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o600)
				if os.IsExist(err) {
					return verifyFile(target, hash, length)
				}
				if err != nil {
					return err
				}
				_, copyErr := io.Copy(out, abortableReader{ctx: ctx, r: f})
				// Cancellation can land after the final read, so ask once more
				// before treating the copy as complete.
				if copyErr == nil {
					copyErr = ctx.Err()
				}
				syncErr := out.Sync()
				closeErr := out.Close()
				if err := errors.Join(copyErr, syncErr, closeErr); err != nil {
					// A partial body must not be left behind looking like a real
					// copy: the destination is a store other steps read back from.
					os.Remove(target)
					return err
				}
				return nil
			}(); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *Store) InstallSnapshots(ctx context.Context, snapshots []db.TrafficEvidenceSnapshot, source string) error {
	return s.WithInstalledSnapshots(ctx, snapshots, source, func() error { return nil })
}

// WithInstalledSnapshots installs and mtime-refreshes all snapshot bodies
// before running restore, pinning GC on this store directory without holding
// an idle PostgreSQL WithEvidenceTx across slow disk/archive restore I/O.
func (s *Store) WithInstalledSnapshots(ctx context.Context, snapshots []db.TrafficEvidenceSnapshot, source string, restore func() error) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	g := acquireDirGate(s.Dir)
	if err := g.lockRestore(ctx); err != nil {
		releaseDirGateRef(s.Dir, g)
		return err
	}
	defer func() {
		g.unlockRestore()
		releaseDirGateRef(s.Dir, g)
	}()
	for _, v := range snapshots {
		if err := ctx.Err(); err != nil {
			return err
		}
		if v.ID != db.TrafficSnapshotID(v) {
			return errors.New("归档证据快照元数据哈希不匹配")
		}
		for _, body := range []struct {
			hash   string
			length int64
		}{{v.ReqHash, v.ReqLen}, {v.RespHash, v.RespLen}} {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := func() error {
				path, err := hashPath(source, body.hash)
				if err != nil {
					return err
				}
				f, err := os.Open(path)
				if err != nil {
					return err
				}
				defer f.Close()
				_, err = s.writeBodyAt(ctx, f, body.length, body.hash)
				return err
			}(); err != nil {
				return err
			}
		}
	}
	if restore == nil {
		return nil
	}
	return restore()
}

func (s *Store) isHashReferenced(ctx context.Context, hash string) (bool, error) {
	var referenced bool
	err := s.DB.WithEvidenceTx(ctx, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx,
			`SELECT EXISTS(SELECT 1 FROM traffic_evidence_snapshots WHERE req_hash=$1 OR resp_hash=$1)`,
			hash,
		).Scan(&referenced)
	})
	return referenced, err
}

// Collect reaps unreferenced snapshots and their blobs.
//
// audit: os.Remove used to run INSIDE the WithEvidenceTx callback. If the
// transaction then failed, or was cancelled, the metadata rows were rolled back
// while the blobs were already gone — leaving rows that point at non-existent
// bodies, i.e. silently lost evidence (downloads and exports fail on it). The
// filesystem has no rollback, so the deletion phase now runs only after the
// metadata changes have committed. A crash between the two phases leaves orphan
// files, which is the harmless direction: the next sweep reaps them.
func (s *Store) Collect(ctx context.Context, now time.Time) error {
	if ctx == nil {
		ctx = context.Background()
	}
	g := acquireDirGate(s.Dir)
	if err := g.lockCollect(ctx); err != nil {
		releaseDirGateRef(s.Dir, g)
		return err
	}
	defer func() {
		g.unlockCollect()
		releaseDirGateRef(s.Dir, g)
	}()
	var refs map[string]bool
	if err := s.DB.WithEvidenceTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.Exec(`UPDATE traffic_evidence_snapshots s SET unreferenced_at=$1
WHERE unreferenced_at IS NULL AND NOT EXISTS(SELECT 1 FROM finding_traffic_bindings b WHERE b.snapshot_id=s.id)`, now); err != nil {
			return err
		}
		if _, err := tx.Exec(`DELETE FROM traffic_evidence_snapshots s WHERE unreferenced_at<$1
AND NOT EXISTS(SELECT 1 FROM finding_traffic_bindings b WHERE b.snapshot_id=s.id)`, now.Add(-24*time.Hour)); err != nil {
			return err
		}
		rows, err := tx.Query(`SELECT req_hash FROM traffic_evidence_snapshots UNION SELECT resp_hash FROM traffic_evidence_snapshots`)
		if err != nil {
			return err
		}
		refs = map[string]bool{}
		for rows.Next() {
			var hash string
			if err := rows.Scan(&hash); err != nil {
				rows.Close()
				return err
			}
			refs[hash] = true
		}
		err = rows.Err()
		rows.Close()
		return err
	}); err != nil {
		return err
	}
	// Metadata is committed; only now is it safe to unlink bodies.
	// 观测:此前 GC 只在失败时打一行日志,成功时完全静默 —— 「回收了多少、回收了
	// 什么」无从得知(OCR/R12)。这里只累加计数并在最后打一行聚合摘要,不在逐个文件上打。
	removedFiles, removedBytes, err := s.collectFiles(ctx, now, refs, s.isHashReferenced)
	if err != nil {
		return err
	}
	if removedFiles > 0 {
		log.Printf("[evidence] 清理完成: 回收未引用证据体 %d 个 / %s（引用中的 %d 个保留；24h 内的新文件不动）",
			removedFiles, humanBytes(removedBytes), len(refs))
	}
	return nil
}

func (s *Store) collectFiles(ctx context.Context, now time.Time, refs map[string]bool, checkRef func(context.Context, string) (bool, error)) (removedFiles int, removedBytes int64, err error) {
	blobsRoot := filepath.Join(s.Dir, "blobs")
	stagingRoot := filepath.Join(s.Dir, ".staging")
	roots := []struct {
		dir     string
		isBlobs bool
	}{
		{dir: blobsRoot, isBlobs: true},
		{dir: stagingRoot, isBlobs: false},
	}
	for _, root := range roots {
		err = filepath.WalkDir(root.dir, func(path string, entry fs.DirEntry, walkErr error) error {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			if os.IsNotExist(walkErr) {
				return nil
			}
			if walkErr != nil {
				return walkErr
			}
			if entry.IsDir() {
				return nil
			}
			if !root.isBlobs {
				info, infoErr := entry.Info()
				if os.IsNotExist(infoErr) {
					return nil
				}
				if infoErr != nil {
					return infoErr
				}
				if now.Sub(info.ModTime()) < 24*time.Hour {
					return nil
				}
				if rmErr := os.Remove(path); rmErr != nil && !os.IsNotExist(rmErr) {
					return rmErr
				} else if rmErr == nil {
					removedFiles++
					removedBytes += info.Size()
				}
				return nil
			}
			hash := strings.TrimSuffix(entry.Name(), ".bin")
			if refs[hash] {
				return nil
			}
			info, infoErr := entry.Info()
			if os.IsNotExist(infoErr) {
				return nil
			}
			if infoErr != nil {
				return infoErr
			}
			if now.Sub(info.ModTime()) < 24*time.Hour {
				return nil
			}
			install := blobInstallLock(hash)
			install.Lock()
			defer install.Unlock()
			info, statErr := os.Stat(path)
			if os.IsNotExist(statErr) {
				return nil
			}
			if statErr != nil {
				return statErr
			}
			if now.Sub(info.ModTime()) < 24*time.Hour {
				return nil
			}
			if checkRef != nil {
				stillRef, refErr := checkRef(ctx, hash)
				if refErr != nil {
					return refErr
				}
				if stillRef {
					return nil
				}
			}
			if rmErr := os.Remove(path); rmErr != nil {
				if os.IsNotExist(rmErr) {
					return nil
				}
				return rmErr
			}
			removedFiles++
			removedBytes += info.Size()
			return nil
		})
		if err != nil {
			return removedFiles, removedBytes, err
		}
	}
	return removedFiles, removedBytes, nil
}

// humanBytes renders a byte count for logs (reclaim summaries). Kept local to
// avoid pulling a formatting dependency into this package.
func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%dB", n)
	}
	div, exp := int64(unit), 0
	for v := n / unit; v >= unit && exp < 3; v /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f%sB", float64(n)/float64(div), string("KMGT"[exp]))
}

func (s *Store) RunGC(ctx context.Context) {
	timer := time.NewTicker(time.Hour)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-timer.C:
			// R218: one GC pass owns no cross-pass state (Collect re-lists the
			// candidates every time), so a panic costs that pass instead of silently
			// ending evidence cleanup for the process lifetime — which would let the
			// evidence directory grow without bound until the next restart.
			panicsafe.Do("evidence-gc", func() {
				if err := s.Collect(ctx, now); err != nil && !errors.Is(err, context.Canceled) {
					log.Printf("[evidence] cleanup failed: %v", err)
				}
			})
		}
	}
}
