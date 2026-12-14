package db

import (
	"bytes"
	"encoding/json"
	"testing"
)

// =====================================================================
// F99 · 缺口 C —— 归档恢复的读取侧不对称（R58 §3「读取侧不对称点」）
//
// 写入侧（F81/F94）在落库前把拼写规范化：ip 走 canonicalAssetIP，
// subdomain.record_type 走 ToUpper(TrimSpace(...))，domain 走 DomainKey，
// service/endpoint 的 url 走 normalizeURL、method 走 ToUpper。
//
// findArchiveAssetNaturalID 却拿【归档里的原始拼写】做等值匹配。归档若产自
// 这些修复之前（含 "cname" 小写 / "2001:0DB8:..." 非规范 IPv6），匹配落空；
// 又因为唯一索引建在**文本列**上，两种拼写并不冲突，于是
//
//   INSERT ... ON CONFLICT DO NOTHING
//
// 照常插入 —— 同一个主机在 assets 里出现两行。
//
// 本文件的两个用例即「修复前红 / 修复后绿」的判据：
//  1. 归档行用修复前拼写时，findArchiveAssetNaturalID 必须命中库内已存在的行。
//  2. 走真实的 restoreArchiveAssets 后，库内该自然键仍只有一行。
// =====================================================================

// f99ArchiveRowFrom 用 row_to_json 取一条**真实**资产行，作为归档 manifest 里的
// 行。必须这么做：assets 有若干 NOT NULL DEFAULT 列，而
// json_populate_record 会把缺失列填成 NULL、绕过默认值（restore 里的 INSERT
// 正是用 json_populate_record）。真实归档是 SELECT * 的快照，所以测试也必须拿
// 完整列集，否则红/绿会被一个 NOT NULL 违例掩盖。
func f99ArchiveRowFrom(t *testing.T, d *DB, id int64) map[string]any {
	t.Helper()
	var raw []byte
	if err := d.QueryRow(`SELECT row_to_json(a) FROM assets a WHERE id=$1`, id).Scan(&raw); err != nil {
		t.Fatalf("加载资产 %d 失败: %v", id, err)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber() // 保住 BIGINT 的精确取值，别经过 float64
	var row map[string]any
	if err := dec.Decode(&row); err != nil {
		t.Fatalf("解析资产 %d 失败: %v", id, err)
	}
	return row
}

// f99FindInTx 在一个只读事务里跑 findArchiveAssetNaturalID。
func f99FindInTx(t *testing.T, d *DB, row map[string]any) (int64, bool) {
	t.Helper()
	tx, err := d.Begin()
	if err != nil {
		t.Fatalf("开启事务失败: %v", err)
	}
	defer tx.Rollback()
	id, found, err := findArchiveAssetNaturalID(tx, row)
	if err != nil {
		t.Fatalf("findArchiveAssetNaturalID 报错: %v", err)
	}
	return id, found
}

// TestF99ArchiveAssetNaturalIDMatchesPreFixSpellings 是核心判据：归档行携带
// 「修复前写入侧会原样存下的拼写」，读取侧必须仍然命中同一行。
//
// 修复前：found=false（红）—— 随后 restore 就插重复行。
// 修复后：found=true 且 id 等于写侧真正落库的那一行（绿）。
func TestF99ArchiveAssetNaturalIDMatchesPreFixSpellings(t *testing.T) {
	d, av2, _ := testSetup(t)
	defer d.Close()
	if d == nil {
		return
	}

	const (
		// 刻意选一个不会与其它用例撞车的地址；写侧会把它规范成 2001:db8:f99::1。
		f99CanonIP  = "2001:db8:f99::1"
		f99LegacyIP = "2001:0DB8:F99:0:0:0:0:1"
		f99Host     = "f99-archive.example.com"
	)
	cleanup := func() {
		_, _ = d.Exec(`DELETE FROM assets WHERE domain=$1 OR domain=$2 OR domain=$3`, f99Host, "f99-sub.example.com", "f99-archive.example")
		_, _ = d.Exec(`DELETE FROM assets WHERE ip=$1 OR ip=$2 OR ip=$3`, f99CanonIP, f99LegacyIP, "2001:db8:f99::2")
		_, _ = d.Exec(`DELETE FROM assets WHERE url LIKE 'http://f99-%' OR url LIKE 'https://f99-%'`)
	}
	cleanup()
	t.Cleanup(cleanup)

	t.Run("ip：非规范 IPv6（修复前拼写）", func(t *testing.T) {
		id, err := av2.UpsertIP(UpsertIPReq{IP: f99LegacyIP})
		if err != nil {
			t.Fatalf("UpsertIP: %v", err)
		}
		row := f99ArchiveRowFrom(t, d, id)
		// 归档产自修复前：里面就是调用方原样传的那串。
		row["ip"] = f99LegacyIP
		got, found := f99FindInTx(t, d, row)
		if !found || got != id {
			t.Fatalf("归档 ip=%q（写侧存的是 %q）匹配失败: found=%v id=%d want=%d —— 读取侧未规范化就会插重复行",
				f99LegacyIP, f99CanonIP, found, got, id)
		}
	})

	t.Run("subdomain：小写 record_type（修复前拼写）", func(t *testing.T) {
		id, err := av2.UpsertSubdomain(UpsertSubdomainReq{
			Domain:      "f99-sub.example.com",
			RecordType:  "cname",
			RecordValue: []string{"target.example.net"},
		})
		if err != nil {
			t.Fatalf("UpsertSubdomain: %v", err)
		}
		row := f99ArchiveRowFrom(t, d, id)
		row["record_type"] = "cname" // 写侧折成 "CNAME"
		got, found := f99FindInTx(t, d, row)
		if !found || got != id {
			t.Fatalf("归档 record_type=%q（写侧存的是 \"CNAME\"）匹配失败: found=%v id=%d want=%d —— 读取侧未折叠就会插重复行",
				row["record_type"], found, got, id)
		}
	})

	t.Run("subdomain：带首尾空白的 record_type", func(t *testing.T) {
		id, err := av2.UpsertSubdomain(UpsertSubdomainReq{
			Domain:      "f99-sub.example.com",
			RecordType:  "CNAME",
			RecordValue: []string{"target.example.net"},
		})
		if err != nil {
			t.Fatalf("UpsertSubdomain: %v", err)
		}
		row := f99ArchiveRowFrom(t, d, id)
		row["record_type"] = "  CNAME  "
		if got, found := f99FindInTx(t, d, row); !found || got != id {
			t.Fatalf("归档 record_type=%q 匹配失败: found=%v id=%d want=%d", row["record_type"], found, got, id)
		}
	})

	t.Run("root_domain：大写/尾点（修复前拼写）", func(t *testing.T) {
		id, err := av2.UpsertRootDomain(UpsertRootDomainReq{Domain: "f99-archive.example"})
		if err != nil {
			t.Fatalf("UpsertRootDomain: %v", err)
		}
		row := f99ArchiveRowFrom(t, d, id)
		row["domain"] = "  F99-Archive.EXAMPLE.  "
		if got, found := f99FindInTx(t, d, row); !found || got != id {
			t.Fatalf("归档 domain=%q 匹配失败: found=%v id=%d want=%d", row["domain"], found, got, id)
		}
	})

	t.Run("service(http)：大小写 scheme/host（修复前拼写）", func(t *testing.T) {
		id, err := av2.UpsertHTTPService(UpsertHTTPServiceReq{URL: "http://f99-svc.example.com/login"})
		if err != nil {
			t.Fatalf("UpsertHTTPService: %v", err)
		}
		row := f99ArchiveRowFrom(t, d, id)
		// normalizeURL 早于 F81/F94 就在写入侧跑，所以 url 这一列从来没有出现过
		// 「修复前拼写」；这里归档带的是**外部来源**的原始 URL（写入侧会把它规范
		// 成库内那一行），读取侧必须用同一个 helper 才对称。
		row["url"] = "HTTP://F99-Svc.EXAMPLE.com/login"
		if got, found := f99FindInTx(t, d, row); !found || got != id {
			t.Fatalf("归档 url=%q 匹配失败: found=%v id=%d want=%d", row["url"], found, got, id)
		}
	})

	t.Run("endpoint：小写 method（修复前拼写）", func(t *testing.T) {
		id, err := av2.UpsertEndpoint(UpsertEndpointReq{URL: "http://f99-svc.example.com/api", Method: "post"})
		if err != nil {
			t.Fatalf("UpsertEndpoint: %v", err)
		}
		row := f99ArchiveRowFrom(t, d, id)
		row["method"] = "post" // 写侧折成 "POST"
		if got, found := f99FindInTx(t, d, row); !found || got != id {
			t.Fatalf("归档 method=%q 匹配失败: found=%v id=%d want=%d", row["method"], found, got, id)
		}
	})
}

// TestF99ArchiveRestoreNoDuplicateRowFromPreFixArchive 走真实恢复路径，直接钉住
// R58 描述的那个后果：**插重复行**。
//
// 修复前：findArchiveAssetNaturalID 落空 → INSERT 不撞唯一索引（文本列不同）
//        → 同一主机两行。
// 修复后：命中已有行 → 只把 task_id 合并进去 → 该自然键仍只有一行。
func TestF99ArchiveRestoreNoDuplicateRowFromPreFixArchive(t *testing.T) {
	d, av2, _ := testSetup(t)
	defer d.Close()
	if d == nil {
		return
	}

	const (
		f99CanonIP  = "2001:db8:f99::2"
		f99LegacyIP = "2001:0DB8:F99:0:0:0:0:2"
		f99Host     = "f99-restore.example.com"
	)
	_, _ = d.Exec(`DELETE FROM assets WHERE ip=$1 OR ip=$2 OR domain=$3`, f99CanonIP, f99LegacyIP, f99Host)
	t.Cleanup(func() {
		_, _ = d.Exec(`DELETE FROM assets WHERE ip=$1 OR ip=$2 OR domain=$3`, f99CanonIP, f99LegacyIP, f99Host)
	})

	ipID, err := av2.UpsertIP(UpsertIPReq{IP: f99LegacyIP})
	if err != nil {
		t.Fatalf("UpsertIP: %v", err)
	}

	task, err := d.CreateTaskWithOptions("f99 archive normalization", "prove no duplicate row", TaskCreateOptions{Name: "f99"})
	if err != nil {
		t.Fatalf("CreateTaskWithOptions: %v", err)
	}
	defer func() { _ = d.DeleteTask(task.ID) }()

	// 归档产自修复前：ip 列是非规范拼写。
	row := f99ArchiveRowFrom(t, d, ipID)
	row["ip"] = f99LegacyIP
	row["task_ids"] = []any{}
	raw, err := json.Marshal([]map[string]any{row})
	if err != nil {
		t.Fatalf("marshal 归档行失败: %v", err)
	}

	tx, err := d.Begin()
	if err != nil {
		t.Fatalf("Begin: %v", err)
	}
	defer tx.Rollback()
	mapping, _, err := restoreArchiveAssets(tx, task.ID, raw)
	if err != nil {
		t.Fatalf("restoreArchiveAssets: %v", err)
	}
	if got := mapping[int64(f99ArchiveID(t, row))]; got != ipID {
		t.Fatalf("归档资产映射错误: got=%d want=%d（归档行必须复用库内已有行）", got, ipID)
	}

	var rows int
	if err := tx.QueryRow(`SELECT count(*) FROM assets WHERE type='ip' AND try_inet(ip)=try_inet($1)`, f99CanonIP).Scan(&rows); err != nil {
		t.Fatalf("统计失败: %v", err)
	}
	if rows != 1 {
		t.Fatalf("同一主机在 assets 里有 %d 行（want 1）—— 归档恢复插了重复行", rows)
	}

	// 复用已有行时必须把 task_id 合并进去，否则恢复等于没恢复。
	var linked bool
	if err := tx.QueryRow(`SELECT $2 = ANY(task_ids) FROM assets WHERE id=$1`, ipID, task.ID).Scan(&linked); err != nil {
		t.Fatalf("检查 task_ids 失败: %v", err)
	}
	if !linked {
		t.Fatalf("复用了已有资产 %d 却没把任务 %d 并入 task_ids", ipID, task.ID)
	}
}

// f99ArchiveID 取出归档行的 id 列（json.Number 或 float64）。
func f99ArchiveID(t *testing.T, row map[string]any) int64 {
	t.Helper()
	if id, ok := jsonInt64(row["id"]); ok {
		return id
	}
	t.Fatalf("归档行缺少可用 id: %#v", row["id"])
	return 0
}

// TestF99ArchiveNaturalIDFoldsExactlyWhatWritersFold 钉住「折叠范围 == 写入侧
// 规范化范围」这条不变式，两个方向都断言：
//
//   - 写入侧**会**规范化的部分（url 的 scheme/host、method 的大小写）→ 必须命中。
//   - 写入侧**不会**规范化的部分（RFC 3986 的 path 大小写）→ 必须不命中。
//
// 只往一个方向测都不够：漏折叠会重现重复行，折叠过头会把两个真实不同的资产
// 合并成一个（比重复行更糟）。
func TestF99ArchiveNaturalIDFoldsExactlyWhatWritersFold(t *testing.T) {
	d, av2, _ := testSetup(t)
	defer d.Close()
	if d == nil {
		return
	}

	_, _ = d.Exec(`DELETE FROM assets WHERE url LIKE '%f99-case.example%'`)
	t.Cleanup(func() { _, _ = d.Exec(`DELETE FROM assets WHERE url LIKE '%f99-case.example%'`) })

	// service(http)：host 大小写是写入侧折叠过的（normalizeURL），必须命中。
	svcID, err := av2.UpsertHTTPService(UpsertHTTPServiceReq{URL: "http://f99-case.example/Svc"})
	if err != nil {
		t.Fatalf("UpsertHTTPService: %v", err)
	}
	svcRow := f99ArchiveRowFrom(t, d, svcID)
	svcRow["url"] = "HTTP://F99-CASE.EXAMPLE/Svc"
	if got, found := f99FindInTx(t, d, svcRow); !found || got != svcID {
		t.Fatalf("service url 的 scheme/host 大小写未折叠: found=%v got=%d want=%d", found, got, svcID)
	}
	// path 大小写是写入侧**不**折叠的（R58 §1.3 明确不应清洗），必须不命中。
	svcRow["url"] = "http://f99-case.example/svc"
	if got, found := f99FindInTx(t, d, svcRow); found {
		t.Fatalf("service url 的 path 大小写被误合并到 id=%d —— 折叠过头了", got)
	}

	// endpoint：method 大小写是写入侧折叠过的，必须命中。
	epID, err := av2.UpsertEndpoint(UpsertEndpointReq{URL: "http://f99-case.example/Api", Method: "post"})
	if err != nil {
		t.Fatalf("UpsertEndpoint: %v", err)
	}
	epRow := f99ArchiveRowFrom(t, d, epID)
	epRow["method"] = "post"
	epRow["url"] = "HTTP://F99-Case.EXAMPLE/Api"
	if got, found := f99FindInTx(t, d, epRow); !found || got != epID {
		t.Fatalf("endpoint method/url 未折叠: found=%v got=%d want=%d", found, got, epID)
	}
	// path 大小写不同 → 另一条端点，必须不命中。
	epRow["url"] = "http://f99-case.example/api"
	if got, found := f99FindInTx(t, d, epRow); found {
		t.Fatalf("endpoint url 的 path 大小写被误合并到 id=%d —— 折叠过头了", got)
	}

	// 同拼写必须照旧命中：折叠不能把匹配整体弄坏。
	exactID, err := av2.UpsertEndpoint(UpsertEndpointReq{URL: "http://f99-case.example/exact", Method: "GET"})
	if err != nil {
		t.Fatalf("UpsertEndpoint: %v", err)
	}
	if got, found := f99FindInTx(t, d, f99ArchiveRowFrom(t, d, exactID)); !found || got != exactID {
		t.Fatalf("同拼写未命中: found=%v got=%d want=%d", found, got, exactID)
	}
}
