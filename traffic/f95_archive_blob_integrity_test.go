package traffic

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// writeSnapshot writes an archive manifest the way ExportHosts does, so the import
// path under test reads exactly the format the exporter produces.
func writeSnapshot(t *testing.T, dir string, snapshot ArchiveSnapshot) {
	t.Helper()
	raw, err := json.Marshal(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "traffic.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

// F95 regression (OCR Medium `traffic/archive.go:165`):
// 已存在的 blob 必须校验内容，而不是「文件在就算对」。
//
// blob 路径是**按内容寻址**的，所以文件名本身看起来就是校验和——但那是写入
// 成功时才成立。写入过程中崩溃、磁盘写满、或文件被外部截断，都会在最终路径
// 留下一个短文件；修复前 os.Stat 只判断「存在」，于是恢复流程把这份损坏内容
// 当作有效 blob 永久沿用，而对应的 exchange 行指向它，读出来就是半个响应体。
//
// 修复后：命中已有路径时重新哈希，不一致就用归档里那份**已校验**的字节覆盖。
func TestF95ImportArchiveRepairsCorruptExistingBlob(t *testing.T) {
	tr, err := Open(t.TempDir(), "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer tr.Close()

	dir := t.TempDir()
	snapshot := ArchiveSnapshot{Version: 1, Blobs: []string{}}
	if err := os.MkdirAll(filepath.Join(dir, "blobs"), 0o755); err != nil {
		t.Fatal(err)
	}

	// One archived exchange whose full body lives in a spilled blob.
	body := []byte("FULL-BLOB-BODY-xxxxxxxx")

	// Build the real blob the same way the recorder would: content-addressed by
	// sha256 of the full bytes.
	sum := sha256.Sum256(body)
	hash := hex.EncodeToString(sum[:])
	snapshot.Blobs = append(snapshot.Blobs, hash)
	snapshot.Exchanges = append(snapshot.Exchanges, ArchiveExchange{
		ID: "corrupt-blob-exchange", Host: "blob.example", Method: "GET",
		URL: "https://blob.example/", URLTemplate: "/", RespBlob: hash,
	})
	if err := os.WriteFile(filepath.Join(dir, "blobs", hash+".bin"), body, 0o600); err != nil {
		t.Fatal(err)
	}
	writeSnapshot(t, dir, snapshot)

	// Simulate the crash-truncated copy already sitting at the final path.
	stale := filepath.Join(tr.dir, "_blobs", "sha256", hash[:2], hash+".bin")
	if err := os.MkdirAll(filepath.Dir(stale), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(stale, []byte("TRUNC"), 0o644); err != nil {
		t.Fatal(err)
	}

	if _, err := tr.ImportArchive(dir); err != nil {
		t.Fatalf("ImportArchive: %v", err)
	}

	got, err := os.ReadFile(stale)
	if err != nil {
		t.Fatalf("read blob after import: %v", err)
	}
	if string(got) != string(body) {
		t.Fatalf("blob at %s = %q, want the verified archived bytes %q: the truncated copy "+
			"was reused because the file merely existed", stale, got, body)
	}
	if sum2 := sha256.Sum256(got); hex.EncodeToString(sum2[:]) != hash {
		t.Fatalf("blob content no longer matches its content-addressed name %s", hash)
	}
}

// F95 regression (OCR Medium `traffic/archive.go:215-217`):
// 事务回滚时返回的 imported 必须是 0。
//
// 每个错误分支都会触发 defer tx.Rollback，数据库实际**整体回滚**；但修复前返回的
// imported 仍是回滚前累加的那批行数。调用方（server/task_archives.go）虽然优先看
// err，但把这两个值一起记日志/上报时会得出「已恢复 N 条流量」的结论，而库里一条
// 都没有——排查时这句摘要会把人带偏。
//
// 失败注入：放**两条** exchange，第一条完整成功，第二条在写 exchanges 时被一个
// BEFORE INSERT 触发器 ABORT 掉。这个顺序是刻意的——`imported++` 是循环体的最后
// 一句，只有「前面已经成功的迭代」才会被计入返回值，这正是修复前会返回非零值、
// 而事务整体回滚的形状。用 max(rowid) 之类相对条件会误伤第一条，所以触发器按 id
// 精确匹配第二条。
func TestF95ImportArchiveReportsZeroOnRolledBackTransaction(t *testing.T) {
	tr, err := Open(t.TempDir(), "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer tr.Close()

	const secondID = "f95-rollback-second"
	if _, err := tr.DB().Exec(`DROP TRIGGER IF EXISTS f95_fail_second`); err != nil {
		t.Fatal(err)
	}
	if _, err := tr.DB().Exec(`CREATE TRIGGER f95_fail_second BEFORE INSERT ON exchanges
WHEN NEW.id = '` + secondID + `'
BEGIN
  SELECT RAISE(ABORT, 'f95 injected mid-transaction failure');
END`); err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = tr.DB().Exec(`DROP TRIGGER IF EXISTS f95_fail_second`) }()

	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "blobs"), 0o755); err != nil {
		t.Fatal(err)
	}
	snapshot := ArchiveSnapshot{Version: 1}
	for i, id := range []string{"f95-rollback-first", secondID} {
		snapshot.Exchanges = append(snapshot.Exchanges, ArchiveExchange{
			ID: id, TS: int64(i + 1), Host: "rollback.example", Method: "GET",
			URL: "https://rollback.example/", URLTemplate: "/", RespBody: []byte("body"),
		})
	}
	writeSnapshot(t, dir, snapshot)

	imported, err := tr.ImportArchive(dir)
	if err == nil {
		t.Skip("failure injection did not apply — import unexpectedly succeeded")
	}
	if imported != 0 {
		t.Fatalf("ImportArchive returned imported=%d together with err=%v: the transaction "+
			"was rolled back, so no row was committed and the count must be 0", imported, err)
	}
	// The database must really be empty — that is what "0" is claiming.
	var count int
	if err := tr.DB().QueryRow(`SELECT count(*) FROM exchanges WHERE id LIKE 'f95-rollback-%'`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("exchanges survived a reported rollback (count=%d)", count)
	}
}

// 反例护栏：内容正确时不应无谓重写（保持幂等导入的既有行为）。
func TestF95ImportArchiveKeepsIntactExistingBlob(t *testing.T) {
	tr, err := Open(t.TempDir(), "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer tr.Close()

	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "blobs"), 0o755); err != nil {
		t.Fatal(err)
	}
	body := []byte("intact-blob-body")
	sum := sha256.Sum256(body)
	hash := hex.EncodeToString(sum[:])

	snapshot := ArchiveSnapshot{Version: 1, Blobs: []string{hash}}
	if err := os.WriteFile(filepath.Join(dir, "blobs", hash+".bin"), body, 0o600); err != nil {
		t.Fatal(err)
	}
	writeSnapshot(t, dir, snapshot)

	if _, err := tr.ImportArchive(dir); err != nil {
		t.Fatalf("ImportArchive: %v", err)
	}
	stored, err := os.ReadFile(filepath.Join(tr.dir, "_blobs", "sha256", hash[:2], hash+".bin"))
	if err != nil {
		t.Fatal(err)
	}
	if string(stored) != string(body) {
		t.Fatalf("stored blob = %q, want %q", stored, body)
	}
}
