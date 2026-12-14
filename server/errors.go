package server

import (
	"errors"
	"log"
	"net/http"
	"runtime"
	"strconv"

	"github.com/Autumn-27/artex/db"
)

// 本文件是 API 层统一的「store/DB 错误 → 对外响应」映射点（F121）。
//
// 背景：全仓曾有 252 处 `writeErr(w, 500, err.Error())`，把 err 的原文直接回显给
// 客户端。这些 err 里混着两类完全不同的东西：
//
//	(a) 驱动/SQL 错误 —— `sql: no rows in result set`、`SQLSTATE 23514`、
//	    `pq: ...`、表名/列名/约束名。这是信息泄露：客户端能据此推断 schema、
//	    确认某行是否存在，且措辞对用户毫无意义（R69 实测 `PUT
//	    /api/asset-intercept/rules/2147483000` 就回显了 `sql: no rows in
//	    result set`）。
//	(b) 业务错误 —— db 包里 `errors.New` 定义的 sentinel，措辞是**有意写给用户看的**
//	    （如「约束不存在」「投递不存在或当前状态不允许重发」）。这是契约，必须原样保留。
//
// writeStoreErr / writeStoreErrMsg 按「已知业务 sentinel → 原样；其余 → 泛化文案 +
// 服务端日志」分流，因此对 (b) 是逐字节行为保持的，只消除 (a)。handler 侧无需再判断
// err 的类型。

// internalErrText 是未知错误对外统一的文案。刻意不包含任何 err 内容：既不回显
// 驱动原文，也不暗示表/列/约束名。用户拿到它应当「稍后重试或查日志」，而不是
// 拿它去猜 schema；排查线索全部留在服务端日志里。
const internalErrText = "服务器内部错误，请稍后重试"

// taskCreateErrText 是 POST /api/tasks 兜底分支的对外文案（F133）。刻意描述动作而非
// 后端：该分支此前是 `writeErr(w, 500, err.Error())`，而建任务事务含 10+ 条 INSERT、
// err 基本都来自 pgx 驱动。实测泄露过：
//
//	POST /api/tasks（连接池关闭）→ 500 {"error":"sql: database is closed"}
//
// 修法是复用已有的 writeStoreErrMsg（F121）：sentinel → 原样回显其面向用户的措辞
// （契约，errors.Is 判定）；其余 → 本文案 + 把原文搬到服务端日志。
//
// 为什么不用「文本白名单」把 `too many source tasks` 之类也判成 400：那会**重新引入
// 泄露**——insertTaskRelations 里 tx.Exec 的驱动错误前缀是原文，而 postgres 的
// `INSERT INTO task_relations` 恰好也叫这个名字。这些输入错误已由 handler 在
// 调用 store 之前用中文 400 拦下（server.go createTask 的校验段），store 侧的英文
// 文案只服务于库内直接调用者（db 包测试/编排路径）。
const taskCreateErrText = "创建任务失败，请稍后重试或查看服务端日志"

// publicErrSentinels 是「措辞面向用户、可安全回显」的 db sentinel 白名单。
//
// 采用**白名单**而非黑名单：新出现的错误默认按「未知 → 泛化」处理，即新增的对外
// 文案必须显式加入本表，而不是默认漏出去。这与既有口径一致：
//   - assetInterceptRuleErr / constraintErr（F116）用 errors.Is 判定 404 sentinel，
//     非 sentinel 一律 500；
//   - server_mgmt.go 的 validateLLMProfile 在写库前把会撞 CHECK 的字段变成可读 400。
//
// 判定用 errors.Is（不是字符串比较），因此 store 层用 %w 包装后依然命中。
var publicErrSentinels = []error{
	db.ErrActiveLLMProfileDelete,
	db.ErrAssetGateUnavailable,
	db.ErrAssetIPInvalid,
	db.ErrAssetInterceptRuleNotFound,
	db.ErrCompanyNameConflict,
	db.ErrCompanyNotFound,
	db.ErrConstraintNotFound,
	db.ErrEvidenceConflict,
	db.ErrEvidenceNotFound,
	db.ErrFindingNotFound,
	db.ErrFindingOriginUnavailable,
	db.ErrIntentStateConflict,
	db.ErrInterceptExecutionUnavailable,
	db.ErrInterceptSessionDeleted,
	db.ErrInterceptTaskDeleted,
	db.ErrInvalidChatMentionCursor,
	db.ErrLLMProfileNotFound,
	db.ErrLLMProfileReferencesChanged,
	db.ErrNotificationChannelNotFound,
	db.ErrNotificationDeliveryNotRetryable,
	db.ErrRetestNotRunning,
	db.ErrSideBusy,
	db.ErrSideParentGone,
	db.ErrSideSessionIdentityConflict,
	db.ErrTaskArchiveDeleteBlocked,
	db.ErrTaskArchiveDependent,
	db.ErrTaskArchiveFormatMismatch,
	db.ErrTaskArchiveIneligible,
	db.ErrTaskArchiveNotFound,
	db.ErrTaskArchiveQueued,
	db.ErrTaskArchiveState,
	db.ErrTaskAssetAssetNotFound,
	db.ErrTaskAssetInvalid,
	db.ErrTaskAssetTaskNotFound,
	db.ErrTaskCategoryInvalid,
	db.ErrTaskCategoryNameConflict,
	db.ErrTaskCategoryNotFound,
	db.ErrTaskCategoryTaskNotFound,
	db.ErrTaskCompanyIDsInvalid,
	db.ErrTaskCompanyNotFound,
	db.ErrTaskTemplateInvalid,
	db.ErrTaskTemplateNameConflict,
	db.ErrTaskTemplateNotFound,
}

// isPublicErr reports whether err is one of the deliberately user-facing db
// sentinels, i.e. its message is part of the API contract and may be echoed.
func isPublicErr(err error) bool {
	for _, sentinel := range publicErrSentinels {
		if errors.Is(err, sentinel) {
			return true
		}
	}
	return false
}

// writeStoreErr answers 500 for a store/DB error without describing the backend.
//
//   - err == nil: no-op, so callers keep their existing `if err != nil` guard shape.
//   - known business sentinel → 500 with the sentinel's own text: byte-identical to
//     the legacy `writeErr(w, 500, err.Error())`, so existing clients/contracts and
//     tests keep passing. (Which of these deserve 404/409 rather than 500 is a
//     separate, per-endpoint decision — see assetInterceptRuleErr/constraintErr for
//     the two F116 already made; this helper deliberately does not change codes.)
//   - anything else → 500 with internalErrText, and the real error written to the
//     server log together with the call site (file:line), so the detail is *moved*
//     rather than dropped.
func writeStoreErr(w http.ResponseWriter, err error) {
	if err == nil {
		return
	}
	if isPublicErr(err) {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	logHiddenErr(err)
	writeErr(w, http.StatusInternalServerError, internalErrText)
}

// writeStoreErrMsg is writeStoreErr with handler-specific public wording (still
// free of internal detail) — e.g. "读取资产拦截规则失败". Pass "" for the generic text.
func writeStoreErrMsg(w http.ResponseWriter, err error, publicMsg string) {
	if err == nil {
		return
	}
	if isPublicErr(err) {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	logHiddenErr(err)
	if publicMsg == "" {
		publicMsg = internalErrText
	}
	writeErr(w, http.StatusInternalServerError, publicMsg)
}

// logHiddenErr records the real cause the client is no longer told about.
//
// The detail is *moved*, not dropped: handlers are spread over ~20 files, and the
// log is the only place the driver text (SQLSTATE, table/column names) survives for
// an operator. The caller's file:line is included because the generic response
// carries no other trace of which endpoint failed.
//
// Both exported wrappers call this directly (neither delegates to the other), so the
// stack depth is identical and Caller(2) is always the handler that reported the error.
func logHiddenErr(err error) {
	where := "?"
	if _, file, line, ok := runtime.Caller(2); ok {
		where = file + ":" + strconv.Itoa(line)
	}
	log.Printf("[api] %s: 内部错误，已对外隐藏细节: %v", where, err)
}
