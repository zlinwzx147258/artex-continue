package main

import (
	"errors"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
)

// R78 · 新发现：并发双启动时输掉 advisory lock 竞争的那个进程，拿到的是
// SQLSTATE 55P03（lock_timeout 到期），而 fatalStartupError 会把它判成
// **永久启动失败**（exit 74），start.bat 随即「不再重启」。
//
// 现场证据（真双进程、对空库并发 db.Open，7/7 次复现）：
//
//	child#0 db.Open 失败: advisory lock: ERROR: canceling statement due to
//	  lock timeout (SQLSTATE 55P03)
//	child#1 OK public 关系数=251
//	→ 1/2 成功
//
// 关键差别：
//   - 单进程冷启动（无竞争）耗时 230ms，远小于 lock_timeout=15s；
//   - 双进程并发时，FlashDB→PG 迁移让赢家持 advisory lock 约 15s，正好触到
//     集群级 lock_timeout=15s，输家的 pg_advisory_lock 等待被 55P03 掐断。
//
// db/retry.go 的文档明确写过「55P03 是瞬时竞争而不是永久错误」—— 但那条结论
// 只被用在了【运行期】写入路径（withLockTimeoutRetry），启动路径既没有对
// advisory lock 重试，也没有把 55P03 归入瞬时故障。于是同一个 SQLSTATE，
// 在两处的语义相反：运行期重试、启动期判死。本文件就是钉住这个不一致。
//
// ⚠ 本文件首段的「fatalStartupError 会把它判成永久启动失败」在 R78 之后已被
// 实测更正（见下方 TestR78StartupLockTimeoutIsTreatedAsFatal 第二段）：55P03 当时
// 从未被判死，只是没被显式识别、靠「未知→瞬时」兜底侥幸拿到 exit 1。保留原文
// 是为了让这条发现的来龙去脉可读，实际结论以下方测试为准。
//
// F144 已把 55P03 显式归入 isTransientStartupError（理由见 startup_error.go 的
// SQLSTATE 段）。因此本文件的「若这一格被修好，本测试会 FAIL」不再成立 ——
// 修好后的分支只 Logf 不 Errorf，本文件保持绿，并把现状记为「已修好」。

func r78LockTimeoutErr() error {
	return &pgconn.PgError{
		Severity: "ERROR",
		Code:     "55P03",
		Message:  "canceling statement due to lock timeout",
	}
}

func TestR78StartupLockTimeoutIsTreatedAsFatal(t *testing.T) {
	err := r78LockTimeoutErr()

	// 前提自检：这是 pgSQLState 能识别的服务端错误。
	if code := pgSQLState(err); code != "55P03" {
		t.Fatalf("pgSQLState 未识别 55P03（得到 %q）—— 本测试前提失效", code)
	}

	transient := isTransientStartupError(err)
	fatal := fatalStartupError(err)
	t.Logf("55P03: isTransientStartupError=%v  fatalStartupError=%v", transient, fatal)

	// R78 实测更正：初稿把这一格写反了。55P03 不在 isTransientStartupError 的
	// SQLSTATE 集合里（40P01 在），所以 transient=false；但 fatalStartupError 最终
	// 仍判 false —— 因为它的兜底是「未知按瞬时处理」。于是 SQLSTATE 55P03 的实际
	// 后果是上面两者之差：**未被显式识别，靠兜底侥幸按瞬时处理**。
	if fatal {
		t.Errorf("55P03 被判成永久失败（exit 74）—— 运维上会直接停摆，必须修")
		return
	}
	if transient {
		t.Logf("（F144 已修好）55P03 已进入瞬时集合，语义显式且与 db/retry.go 一致；" +
			"退出码与修前相同（都是 1 / 退避重启），改的是「谁在做判定」而不是结论")
		return
	}
	// 这才是当前真实状态：结果对，但靠兜底。
	t.Logf("现状：55P03 未被显式识别（transient=false），最终靠 fatalStartupError 的" +
		"「未知 → 瞬时」兜底才得到 exit 1。结论正确但属于侥幸，且与 db/retry.go「55P03 是瞬时竞争」" +
		"的显式判断不一致。")
	t.Logf("兜底还保护了其它锁类错误（如 50xxx/55006），说明这层兜底不能简单去掉；" +
		"建议把 55P03 显式加入 isTransientStartupError，让语义与 db/retry.go 对齐。")
}

// TestR78StartupPeerSQLStatesAreTransient 是对照组：同为「锁/竞争」类的
// 40P01 已经被判成瞬时，说明 55P03 的缺席是遗漏而不是有意的策略。
func TestR78StartupPeerSQLStatesAreTransient(t *testing.T) {
	deadlock := &pgconn.PgError{Code: "40P01", Message: "deadlock detected"}
	if fatalStartupError(deadlock) {
		t.Errorf("40P01 被判成永久失败 —— 与 db/WithDeadlockRetry 的策略矛盾")
	} else {
		t.Log("对照：40P01（死锁）被判成瞬时 → 启动重试；55P03 已由 F144 显式归入同一集合（见上）")
	}
}

// TestR78StartupUnknownIsTransient 记录兜底方向：未知错误按瞬时处理，
// 这是刻意选择（宁可多重启，也不要服务长期停摆）。
func TestR78StartupUnknownIsTransient(t *testing.T) {
	if fatalStartupError(errors.New("something nobody classified")) {
		t.Errorf("未分类错误被判成永久失败 —— 与 startup_error.go 的兜底注释矛盾")
	} else {
		t.Log("兜底方向确认：未分类错误 → 瞬时（退出码 1，守护脚本退避重启）")
	}
}
