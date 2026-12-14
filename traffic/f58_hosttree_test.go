package traffic

import (
	"os"
	"path/filepath"
	"testing"
)

// TestF58HostTreePathRejectsInternalDirs 锁住 OCR 缺陷 101：精确删除接口收到的
// host 会经 sanitize 直接拼成目录路径交给 stageTreesForArchive（rename 进
// _delete_staging，提交后由 reapStage 真删）。sanitize 只替换少数特殊字符，
// 既不拒绝 _index/_blobs/_ca 这些库自身目录，也不拒绝 "." / ".."，于是
// host="_index" 就能把正在使用的 SQLite 索引目录移走删掉。
func TestF58HostTreePathRejectsInternalDirs(t *testing.T) {
	dir := t.TempDir()
	tr, err := Open(dir, "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer tr.Close()

	// 库自身的目录必须存在且不被 hostTreePath 接受，否则这个测试没意义。
	for _, internal := range []string{"_index", "_blobs", "_ca"} {
		if _, err := os.Stat(filepath.Join(dir, internal)); err != nil {
			t.Fatalf("内部目录 %s 不存在，测试前提不成立: %v", internal, err)
		}
	}
	// "_" 不在此列：sanitize 会把空串/"_" 归一成 "root"（合法主机树名），
	// 结果不指向任何库内部目录，是既有的安全行为。
	for _, bad := range []string{"_index", "_blobs", "_ca", "_delete_staging", ".", ".."} {
		if got, err := tr.hostTreePath(bad); err == nil {
			t.Fatalf("hostTreePath(%q) 应被拒绝，却返回 %q", bad, got)
		}
	}

	// 合法主机名仍然可用，且落在流量根目录下。
	good, err := tr.hostTreePath("example.com")
	if err != nil {
		t.Fatalf("hostTreePath(example.com): %v", err)
	}
	if !pathWithin(dir, good) {
		t.Fatalf("合法 host 的路径 %q 不在流量根目录内", good)
	}
}

// TestF58StageDeleteHostsExactRejectsInternalHost 是上面那条的端到端版本：
// 直接用 host="_index" 调精确删除，必须报错，且索引目录必须原地不动。
func TestF58StageDeleteHostsExactRejectsInternalHost(t *testing.T) {
	dir := t.TempDir()
	tr, err := Open(dir, "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer tr.Close()

	indexDir := filepath.Join(dir, "_index")
	before, err := os.Stat(indexDir)
	if err != nil {
		t.Fatalf("索引目录不存在，测试前提不成立: %v", err)
	}

	if _, err := tr.StageDeleteHostsExact([]string{"_index"}); err == nil {
		t.Fatalf("StageDeleteHostsExact(_index) 应拒绝内部目录")
	}
	after, err := os.Stat(indexDir)
	if err != nil {
		t.Fatalf("索引目录被移走/删除: %v", err)
	}
	if !after.IsDir() || after.ModTime() != before.ModTime() {
		t.Fatalf("索引目录被改动")
	}
}

// TestF58DeleteHostIgnoresReservedIndexRows 保证放宽后的过滤不会让 DeleteHost
// 因为索引里存在保留名 host 行而整体失败：这些目录被跳过，其余删除照常进行。
func TestF58DeleteHostIgnoresReservedIndexRows(t *testing.T) {
	dir := t.TempDir()
	tr, err := Open(dir, "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer tr.Close()

	// 制造一行 host 恰好是保留名的索引记录（模拟抓到了非法 Host 头）。
	if _, err := tr.DB().Exec(`INSERT INTO exchanges(id,ts,host,method,url_template,url,status,content_type,req_len,resp_len,path)
VALUES(?,?,?,?,?,?,?,?,?,?,?)`, "f58-reserved-1", 1, "_index", "GET", "/", "http://_index/", 200, "text/plain", 0, 0, ""); err != nil {
		t.Fatal(err)
	}
	// 同一次删除里包含一个真实 host 目录，验证它仍被正常处理。
	if _, err := tr.DB().Exec(`INSERT INTO exchanges(id,ts,host,method,url_template,url,status,content_type,req_len,resp_len,path)
VALUES(?,?,?,?,?,?,?,?,?,?,?)`, "f58-real-1", 1, "f58delete.example", "GET", "/", "http://f58delete.example/", 200, "text/plain", 0, 0, ""); err != nil {
		t.Fatal(err)
	}
	realDir := filepath.Join(dir, "f58delete.example")
	if err := os.MkdirAll(realDir, 0o755); err != nil {
		t.Fatal(err)
	}

	n, err := tr.DeleteHost("f58delete.example")
	if err != nil {
		t.Fatalf("DeleteHost 不该因为保留名 host 行而失败: %v", err)
	}
	if n != 1 {
		t.Fatalf("deleted=%d, want 1", n)
	}
	if _, err := os.Stat(realDir); err == nil {
		t.Fatalf("真实 host 目录未被删除")
	}
	if _, err := os.Stat(filepath.Join(dir, "_index", "index.sqlite")); err != nil {
		t.Fatalf("SQLite 索引被误删: %v", err)
	}
}
