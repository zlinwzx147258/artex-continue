package evidence

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
)

func f402MakeSnapshot(t *testing.T, sourceDir string, reqBody, respBody []byte) db.TrafficEvidenceSnapshot {
	t.Helper()
	writeBlob := func(b []byte) string {
		sum := sha256.Sum256(b)
		h := hex.EncodeToString(sum[:])
		p, err := hashPath(sourceDir, h)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, b, 0o600); err != nil {
			t.Fatal(err)
		}
		return h
	}
	snap := db.TrafficEvidenceSnapshot{
		SourceTrafficID: "f402-tx-1",
		CapturedAt:      time.Now().Unix(),
		URL:             "https://example.test/api",
		Method:          "POST",
		Status:          200,
		ContentType:     "application/json",
		ReqHead:         "POST /api HTTP/1.1\nHost: example.test\n",
		RespHead:        "HTTP/1.1 200 OK\n",
		ReqHash:         writeBlob(reqBody),
		RespHash:        writeBlob(respBody),
		ReqLen:          int64(len(reqBody)),
		RespLen:         int64(len(respBody)),
	}
	snap = snap.Normalize()
	snap.ID = db.TrafficSnapshotID(snap)
	return snap
}

func TestF402B08CollectRespectsLockMtimeRefreshAndRefRecheck(t *testing.T) {
	dir := t.TempDir()
	s := New(nil, nil, dir)
	body := []byte("f402-reused-evidence-body")
	h, err := s.writeBodyAt(context.Background(), bytes.NewReader(body), int64(len(body)), "")
	if err != nil {
		t.Fatal(err)
	}
	blobPath, err := hashPath(dir, h)
	if err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(blobPath, old, old); err != nil {
		t.Fatal(err)
	}

	// Case 1: Hold blobInstallLock while simulating a concurrent writeBodyAt
	// refreshing mtime before Collect can unlink the candidate blob.
	lock := blobInstallLock(h)
	lock.Lock()
	done := make(chan error, 1)
	go func() {
		_, _, err := s.collectFiles(context.Background(), time.Now(), map[string]bool{}, func(context.Context, string) (bool, error) {
			return false, nil
		})
		done <- err
	}()
	// Give collectFiles a moment to pass the unlocked pre-check and block on blobInstallLock.
	time.Sleep(30 * time.Millisecond)
	now := time.Now()
	if err := os.Chtimes(blobPath, now, now); err != nil {
		lock.Unlock()
		t.Fatal(err)
	}
	lock.Unlock()
	if err := <-done; err != nil {
		t.Fatalf("collectFiles failed: %v", err)
	}
	if _, err := os.Stat(blobPath); err != nil {
		t.Fatalf("collectFiles unlinked blob whose mtime was refreshed under lock: %v", err)
	}

	// Case 2: Even when mtime is >24h old (e.g., future now), DB re-check returning true keeps the blob.
	if err := os.Chtimes(blobPath, old, old); err != nil {
		t.Fatal(err)
	}
	removed, _, err := s.collectFiles(context.Background(), time.Now(), map[string]bool{}, func(_ context.Context, gotHash string) (bool, error) {
		if gotHash != h {
			t.Errorf("unexpected hash re-checked: %s", gotHash)
		}
		return true, nil
	})
	if err != nil {
		t.Fatalf("collectFiles with ref recheck failed: %v", err)
	}
	if removed != 0 {
		t.Fatalf("expected 0 removed when DB re-check reports referenced, got %d", removed)
	}
	if _, err := os.Stat(blobPath); err != nil {
		t.Fatalf("blob should still exist after ref recheck returned true: %v", err)
	}

	// Case 3: Unreferenced & >24h old blob is reaped cleanly; missing staging file does not error.
	stagingFile := filepath.Join(dir, ".staging", "body-old")
	if err := os.MkdirAll(filepath.Dir(stagingFile), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(stagingFile, []byte("tmp"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(stagingFile, old, old); err != nil {
		t.Fatal(err)
	}
	removed, _, err = s.collectFiles(context.Background(), time.Now(), map[string]bool{}, func(context.Context, string) (bool, error) {
		return false, nil
	})
	if err != nil {
		t.Fatalf("collectFiles reap failed: %v", err)
	}
	if removed != 2 {
		t.Fatalf("expected 2 removed (blob + stale staging), got %d", removed)
	}
	if _, err := os.Stat(blobPath); !os.IsNotExist(err) {
		t.Fatalf("expected blob removed, stat err=%v", err)
	}
}

func TestF402B08WriteBodyAtRefreshesMtimeOnReuse(t *testing.T) {
	dir := t.TempDir()
	s := New(nil, nil, dir)
	body := []byte("f402-reuse-mtime-body")
	h, err := s.writeBodyAt(context.Background(), bytes.NewReader(body), int64(len(body)), "")
	if err != nil {
		t.Fatal(err)
	}
	blobPath, err := hashPath(dir, h)
	if err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-72 * time.Hour)
	if err := os.Chtimes(blobPath, old, old); err != nil {
		t.Fatal(err)
	}
	h2, err := s.writeBodyAt(context.Background(), bytes.NewReader(body), int64(len(body)), h)
	if err != nil {
		t.Fatal(err)
	}
	if h2 != h {
		t.Fatalf("hash mismatch: got %s want %s", h2, h)
	}
	info, err := os.Stat(blobPath)
	if err != nil {
		t.Fatal(err)
	}
	if time.Since(info.ModTime()) > time.Minute {
		t.Fatalf("expected mtime refreshed on reuse, got %v", info.ModTime())
	}
}

func TestF402B43WithInstalledSnapshotsNoDBTxHonorsCtxAndPinsGC(t *testing.T) {
	destDir := t.TempDir()
	srcDir := t.TempDir()
	snap := f402MakeSnapshot(t, srcDir, []byte("req-payload"), []byte("resp-payload"))

	// Nil DB proves WithInstalledSnapshots does NOT open WithEvidenceTx across
	// disk blob installation or restore().
	s := New(nil, nil, destDir)

	// Cancelled ctx must abort before installing blobs or invoking restore.
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	restoreCalled := false
	err := s.WithInstalledSnapshots(canceledCtx, []db.TrafficEvidenceSnapshot{snap}, srcDir, func() error {
		restoreCalled = true
		return nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if restoreCalled {
		t.Fatal("restore callback should not run when ctx is already canceled")
	}

	// Pre-seed an old copy of resp blob in destDir and verify WithInstalledSnapshots
	// refreshes its mtime BEFORE calling restore, and blocks Collect on a second
	// *Store instance pointing at the same directory (like Server.evidenceStore()).
	respPath, err := hashPath(destDir, snap.RespHash)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(respPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(respPath, []byte("resp-payload"), 0o600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-72 * time.Hour)
	if err := os.Chtimes(respPath, old, old); err != nil {
		t.Fatal(err)
	}

	entered := make(chan struct{})
	release := make(chan struct{})
	finished := make(chan error, 1)
	go func() {
		finished <- s.WithInstalledSnapshots(context.Background(), []db.TrafficEvidenceSnapshot{snap}, srcDir, func() error {
			info, statErr := os.Stat(respPath)
			if statErr != nil {
				return statErr
			}
			if time.Since(info.ModTime()) > time.Minute {
				return errors.New("resp blob mtime was not refreshed before restore()")
			}
			close(entered)
			<-release
			return nil
		})
	}()
	<-entered

	// A separate *Store pointing at the same Dir must be blocked by the restore gate.
	otherStore := New(nil, nil, destDir)
	shortCtx, shortCancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	collectErr := otherStore.Collect(shortCtx, time.Now().Add(72*time.Hour))
	shortCancel()
	close(release)
	if !errors.Is(collectErr, context.DeadlineExceeded) {
		t.Fatalf("expected Collect to block with DeadlineExceeded during active restore, got %v", collectErr)
	}
	if err := <-finished; err != nil {
		t.Fatalf("WithInstalledSnapshots failed: %v", err)
	}
}
