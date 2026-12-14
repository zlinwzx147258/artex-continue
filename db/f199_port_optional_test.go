package db

// F199 回归守卫 —— 真因 B：`port is required` 的硬性拒绝。
//
// F195 实测：`port is required` 命中 9 次调用、共拒绝 20 个 item，单次最多 7 条全灭；
// 而生产 2868 条资产中有 812 条无端口 —— 「端口未知」是常态，不是非法输入。
// 触发条件只有一个：type=service 且 url 为空（走 UpsertOtherService）。
//
// 修法要点（两条必须同时成立，缺一即回归）：
//  1. 端口未知不再拒绝：Port=0 表示「待补」，落库为 NULL
//     （assets_port_check 是 CHECK (port BETWEEN 1 AND 65535)，NULL 走三值逻辑通过，
//     因此无需放宽该 CHECK —— 动既有表定义风险更大）。
//  2. 去重语义必须保住：uq_av2_service_other 的 port 已包 COALESCE(port,0)，
//     否则唯一索引里 NULL 互不相等 → 同一 host+同一服务名会被重复插入。
//     COALESCE 一旦丢了，TestF199UnknownPortKeepsDedup 立刻失败。

import (
	"strings"
	"testing"
)

const (
	f199Domain  = "f199-port-optional.example.com"
	f199Domain2 = "f199-port-dedup.example.com"
)

func f199Cleanup(d *DB) func() {
	return func() {
		d.Exec(`DELETE FROM assets WHERE domain IN ($1,$2)`, f199Domain, f199Domain2)
	}
}

// TestF199UnknownPortIsAccepted 红/绿：修前 UpsertOtherService(Port:0) 返回
// "port is required"，修后写入成功且 port 为 NULL（待补）。
func TestF199UnknownPortIsAccepted(t *testing.T) {
	d, av2, _ := testSetup(t)
	defer d.Close()
	defer f199Cleanup(d)()

	id, err := av2.UpsertOtherService(UpsertOtherServiceReq{
		Domain:      f199Domain,
		Port:        0, // 端口未知 —— 修前就是这里的硬拒
		ServiceName: "ssh",
	})
	if err != nil {
		t.Fatalf("端口未知必须被接受（F199），实际报错: %v", err)
	}
	if id == 0 {
		t.Fatal("端口未知时未返回资产 id")
	}

	var portNull bool
	var svc string
	if err := d.QueryRow(`SELECT port IS NULL, COALESCE(service_name,'') FROM assets WHERE id=$1`, id).
		Scan(&portNull, &svc); err != nil {
		t.Fatalf("读回资产失败: %v", err)
	}
	if !portNull {
		t.Error("未知端口应落库为 NULL（表示待补）；存 0 会撞 assets_port_check 的 1-65535 约束")
	}
	if svc != "ssh" {
		t.Errorf("service_name=%q, want ssh", svc)
	}
	t.Logf("F199 绿：未知端口已接受，资产 id=%d service=%s port=NULL", id, svc)
}

// TestF199UnknownPortKeepsDedup 锁住「放宽 port」不能顺手废掉去重。
//
// 同一个 (domain, service_name) 连续写两次（都无端口）必须收敛成 1 行：
// 这正是 COALESCE(port,0) 的作用。若索引退回裸 port，NULL 彼此不相等，
// 两次插入会留两行 —— 这个用例就是那道防线。
func TestF199UnknownPortKeepsDedup(t *testing.T) {
	d, av2, _ := testSetup(t)
	defer d.Close()
	defer f199Cleanup(d)()

	first, err := av2.UpsertOtherService(UpsertOtherServiceReq{
		Domain: f199Domain2, Port: 0, ServiceName: "mysql",
	})
	if err != nil {
		t.Fatalf("第一次写入失败: %v", err)
	}
	second, err := av2.UpsertOtherService(UpsertOtherServiceReq{
		Domain: f199Domain2, Port: 0, ServiceName: "mysql",
	})
	if err != nil {
		t.Fatalf("第二次写入失败: %v", err)
	}
	if first != second {
		t.Errorf("同 domain+同 service_name 的无端口服务应复用同一行（去重失效）：first=%d second=%d", first, second)
	}
	var n int
	if err := d.QueryRow(`SELECT COUNT(*) FROM assets WHERE type='service' AND service_type='other' AND domain=$1 AND service_name='mysql'`, f199Domain2).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Errorf("去重后应恰好 1 行，实际 %d 行 —— COALESCE(port,0) 是否还在 uq_av2_service_other 里？", n)
	}
	t.Logf("F199 绿：无端口服务去重仍然生效，行数=%d，id=%d", n, first)
}

// TestF199DedupIndexCarriesCoalesce 纯 Go 断言：schema.sql 里的去重键必须把 port
// 包在 COALESCE 里。不连库，任何人不小心把索引改回裸 port 都会立刻失败。
func TestF199DedupIndexCarriesCoalesce(t *testing.T) {
	if !strings.Contains(schemaSQL, "COALESCE(port,0)") {
		t.Fatal("schema.sql 的 uq_av2_service_other 丢了 COALESCE(port,0)：NULL 端口将无法去重")
	}
	// 反向断言：不能存在「裸 port」版本的索引定义（旧写法）。
	bare := "COALESCE(ip,''), port, service_name"
	if strings.Contains(schemaSQL, bare) {
		t.Errorf("schema.sql 仍含旧索引定义 %q（port 未 COALESCE，NULL 端口去重失效）", bare)
	}
}

// TestF199RangeStillRejected 放宽 ≠ 不校验：负数与超范围端口仍必须拒绝，
// 且文案要给出补法（F195：原文案「port is required」不提示怎么填）。
func TestF199RangeStillRejected(t *testing.T) {
	d, av2, _ := testSetup(t)
	defer d.Close()
	defer f199Cleanup(d)()

	for _, bad := range []int{-1, 70000} {
		_, err := av2.UpsertOtherService(UpsertOtherServiceReq{
			Domain: f199Domain, Port: bad, ServiceName: "ssh",
		})
		if err == nil {
			t.Errorf("port=%d 应被拒绝", bad)
			continue
		}
		if !strings.Contains(err.Error(), "端口未知") {
			t.Errorf("拒绝文案应告诉模型怎么补（含「端口未知」指引），实际: %v", err)
		}
	}

	// service_name 缺失的文案同样要给出补法。
	_, err := av2.UpsertOtherService(UpsertOtherServiceReq{
		Domain: f199Domain, Port: 0, ServiceName: "",
	})
	if err == nil {
		t.Fatal("service_name 为空应被拒绝")
	}
	if !strings.Contains(err.Error(), "port=0") {
		t.Errorf("service_name 缺失文案应提示端口可填 0/省略，实际: %v", err)
	}
}
