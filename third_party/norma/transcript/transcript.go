// Package transcript persists a conversation to an append-only JSONL log on
// disk and reconstructs it for resume. The main session is written to
// <dir>/<sessionID>.jsonl; each
// subagent is written to its own sidechain file under
// <dir>/<sessionID>/subagents/agent-<agentID>.jsonl, so subagent tokens are
// counted and stored separately (aggregate them offline if needed).
//
// The log is the full-fidelity history: every user/assistant/tool message is
// recorded as it is born. When compaction inserts a boundary, the post-boundary
// working set — the boundary marker, the summary, and the kept recent tail — is
// ALSO persisted as messages, so a cold-start resume restores the COMPACTED view
// (via llm.MessagesForAPI, which slices from the last boundary) instead of
// replaying raw history and re-summarizing. The kept tail
// is re-recorded after the boundary (it also exists earlier as births); only the
// post-boundary copy reaches the model. Lightweight working-set edits that do not
// add a boundary (MicroCompact tool-result clearing) stay ephemeral and
// are not persisted. A separate Type=="boundary" record is written for
// observability and is skipped during reconstruction.
package transcript

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/Autumn-27/norma/llm"
)

// Record is one line of a JSONL transcript.
type Record struct {
	UUID        string            `json:"uuid"`
	ParentUUID  string            `json:"parent_uuid,omitempty"`
	SessionID   string            `json:"session_id"`
	AgentID     string            `json:"agent_id,omitempty"`
	IsSidechain bool              `json:"is_sidechain,omitempty"`
	Timestamp   string            `json:"timestamp"`
	Type        string            `json:"type"` // "message" | "boundary"
	Message     *llm.Message      `json:"message,omitempty"`
	Usage       *llm.Usage        `json:"usage,omitempty"`    // assistant turns only
	Boundary    *llm.BoundaryMeta `json:"boundary,omitempty"` // Type=="boundary"
}

// Store is a directory of session transcripts.
type Store struct {
	dir string
	mu  sync.Mutex // serializes appends across writers in this process
}

// NewStore returns a Store rooted at dir (created lazily on first write).
func NewStore(dir string) *Store { return &Store{dir: dir} }

// MainPath is the JSONL file for a top-level session.
func (s *Store) MainPath(sessionID string) string {
	return filepath.Join(s.dir, sessionID+".jsonl")
}

// AgentPath is the sidechain JSONL file for a subagent of a session.
func (s *Store) AgentPath(sessionID, agentID string) string {
	return filepath.Join(s.dir, sessionID, "subagents", "agent-"+agentID+".jsonl")
}

// Append writes records to path as JSONL, creating parent directories. It is
// safe for concurrent use within the process.
//
// F397 · 落盘前必须 fsync。
//
// 生产实证（`exp14-main` 第 1617 行）：`[2815 字节零][199 字节完整合法 JSON][LF]`。
// 尾部 JSON 能正常 Unmarshal（正文是「继续」，parent_uuid 为空 = 重启后首条），
// 且下一行的 parent_uuid 正是它 —— 说明**应用层认为写入完全成功，UUID 链照常推进**。
// 损坏的是它**前面**的 2815 字节。
//
// 机理（`fsutil file queryvaliddata` 证实 VDL == Size 且非 sparse，故不是预分配空洞）：
//
//	Flush 只把字节交给内核页缓存就返回成功
//	→ NTFS 更新文件长度（元数据受 journal 保护，先落盘）
//	→ 进程被杀/断电，数据页丢失
//	→ 下次 O_APPEND 从**新** EOF 追加，形成「零段 + 完整记录」
//
// 这不是孤例：`exp15-planner` 第 1952 行是同形（2404 零字节 + 107303 字节完整 JSON），
// 约每 2 万行 1 次；exp14-main 有 39 条空 parent 记录（重启 39 次）只有 1 次零洞
// ⇒ 约 1/39 的重启伴随一次。
//
// **为什么值得付这个成本**：transcript 是完整保真历史，它的完整性直接决定 agent 能否
// 跨轮记忆。一个零洞让主 agent 丢了 1981 条记录（55% 历史）、持续 5 天无人发现。
// 而 fsync 的成本是每条消息 1–5 ms（SSD），相对一轮 10–60 s 的延迟可以忽略。
//
// 注意：LoadTolerant 已让「读到坏行」不再致命，但那只治**症状**；fsync 治的是**成因**。
// 两者都要有：fsync 防止新的零洞，容错读取保证历史数据哪怕再次损坏也能尽量救回。
func (s *Store) Append(path string, recs ...Record) error {
	if len(recs) == 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	w := bufio.NewWriter(f)
	for _, r := range recs {
		b, err := json.Marshal(r)
		if err != nil {
			return err
		}
		if _, err := w.Write(b); err != nil {
			return err
		}
		if err := w.WriteByte('\n'); err != nil {
			return err
		}
	}
	if err := w.Flush(); err != nil {
		return err
	}
	// F397: Flush 只保证「交给内核」，Sync 才保证「落盘」。没有这一行，
	// 上面的零洞必然复发（成因见函数头注释）。
	//
	// 包一层 errSyncUnconfirmed 让 report 能区分「字节没写进去」和
	// 「写了但落盘未确认」—— 两者对运维的含义完全不同。
	if err := f.Sync(); err != nil {
		return fmt.Errorf("%w: transcript: sync %s: %w", errSyncUnconfirmed, path, err)
	}
	return nil
}

// Load reads all records from a transcript file. A missing file yields no
// records and no error (a fresh session).
//
// F395: 坏行跳过，不再致命。
//
// 生产实测（task 14 `exp14-main`，2026-11-23）：3598 行里第 **1617 行（line L1617）** 是 NUL 填充
// （`invalid character '\x00'`），其中一条是 3009 个零字节，前后两行完全正常。
// 因为 Load 在**第一行**坏数据就 return，自 2026-11-18 起每次恢复都失败，主 agent
// 全程在没有历史的情况下运行：
//
//	[transcript] 主 agent 会话 exp14-main 恢复失败，本轮将在无历史上下文的情况下继续
//	(此前对话可能丢失)：transcript: corrupt line: invalid character '\x00' ...
//
// 损坏是真的，但是**局部的**：NUL 填充行是撕裂写/预分配空洞，周围记录完好。
// 因为一行坏掉就丢弃整个文件，把「可恢复的损坏」变成「全部历史丢失」—— 比损坏本身更糟。
//
// 所以坏行现在计入 `skipped` 并继续，其余正常加载。计数返回给调用方，让它能
// **说出来**而不是假装历史完整。损坏记录**绝不**被解释（未解析的行无法向对话注入任何内容）。
//
// I/O 错误（`sc.Err()`）仍然返回 —— 那不是行级损坏，不能被掩盖。
func (s *Store) Load(path string) ([]Record, error) {
	recs, _, err := s.LoadTolerant(path)
	return recs, err
}

// LoadTolerant is Load with the number of skipped lines reported. See Load.
func (s *Store) LoadTolerant(path string) (recs []Record, skipped int, err error) {
	f, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, 0, nil
		}
		return nil, 0, err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 64*1024*1024) // tolerate large tool results
	for sc.Scan() {
		line := sc.Bytes()
		if len(line) == 0 {
			continue
		}
		// 纯 NUL 填充是物理损坏，不是 schema 错误。
		//
		// R397 Q1 · 但**不要整行丢掉**。生产那行是 `[2815×0x00][198B 完整合法 JSON]`：
		// 零段是撕裂写的空洞，尾段是**完好的一条记录**（「继续」消息）。整行丢弃
		// 等于把可无损救回的数据一起扔掉。先试着把尾段当独立记录解析回来。
		if idx := bytes.IndexByte(line, 0); idx >= 0 {
			if r, ok := recoverTailRecord(line[idx:]); ok {
				recs = append(recs, r)
			}
			skipped++
			continue
		}
		var r Record
		if err := json.Unmarshal(line, &r); err != nil {
			skipped++
			continue
		}
		recs = append(recs, r)
	}
	return recs, skipped, sc.Err()
}

// recoverTailRecord 尝试把「NUL 空洞之后的尾部字节」解析成一条合法记录。
//
// 撕裂写的形态是「零段 + 完整记录」：零段是丢失的数据，尾段是**写成功但被
// 空洞前缀污染**的那条。尾段本身是合法 JSON 时，它承载的信息是真实且可用的。
//
// 只在尾部**恰好**是一条完整记录时采纳（json.Unmarshal 不接受尾随垃圾，
// 所以 `[零][记录][零]` 或 `[零][半条记录]` 都会失败、返回 false）。
func recoverTailRecord(tail []byte) (Record, bool) {
	tail = bytes.TrimLeft(tail, "\x00")
	if len(tail) == 0 {
		return Record{}, false
	}
	var r Record
	if err := json.Unmarshal(tail, &r); err != nil {
		return Record{}, false
	}
	// 空记录（UUID 为空）不是真实数据，别把垃圾当记录。
	if r.UUID == "" {
		return Record{}, false
	}
	return r, true
}

// Messages reconstructs the raw conversation and cumulative usage from records.
// Boundary records are skipped — the working set is rebuilt by compaction on the
// next turn, not replayed from disk.
func Messages(recs []Record) ([]llm.Message, llm.Usage) {
	var msgs []llm.Message
	var total llm.Usage
	for _, r := range recs {
		if r.Type == "boundary" || r.Message == nil {
			continue
		}
		msgs = append(msgs, *r.Message)
		if r.Usage != nil {
			total.Add(*r.Usage)
		}
	}
	return msgs, total
}

// LastUUID returns the UUID of the last record, for continuing the parent chain.
func LastUUID(recs []Record) string {
	if len(recs) == 0 {
		return ""
	}
	return recs[len(recs)-1].UUID
}

// Writer binds a Store, a file path, and a session/agent identity, assigning a
// UUID and parent link to each record. It satisfies harness.Recorder. Append
// errors are retained (see Err) rather than panicking, so a failing disk
// degrades to in-memory operation instead of crashing the agent loop — but they
// are no longer silent: the first failure is reported once (see OnWarn) and the
// host can surface the rest by checking Err when the session ends.
type Writer struct {
	store       *Store
	path        string
	sessionID   string
	agentID     string
	isSidechain bool

	mu     sync.Mutex
	last   string
	now    func() time.Time
	err    error
	warned bool // first failure already reported (prevents a log storm)
	// R399 · sync 告警的**独立**一次性命额。持续 fsync 失败会每条记录都失败，
	// 没有这个开关就是 log storm；但也不能复用 warned —— 那会把额度让给低危事件，
	// 之后真正的 Flush 失败（字节真丢）就再也不会报。
	syncWarned bool
	onWarn     func(error)                             // host alerting hook; nil = standard logger
	appendFn   func(path string, recs ...Record) error // optional test seam; nil -> store.Append
}

// NewWriter returns a Writer for a fresh transcript file. agentID == "" writes
// the main session file; a non-empty agentID writes a subagent sidechain.
func (s *Store) NewWriter(sessionID, agentID string) *Writer {
	w := &Writer{store: s, sessionID: sessionID, agentID: agentID, now: time.Now}
	if agentID == "" {
		w.path = s.MainPath(sessionID)
	} else {
		w.path = s.AgentPath(sessionID, agentID)
		w.isSidechain = true
	}
	return w
}

// ResumeWriter returns a Writer that continues an existing main-session file,
// chaining new records after lastUUID.
func (s *Store) ResumeWriter(sessionID, lastUUID string) *Writer {
	w := s.NewWriter(sessionID, "")
	w.last = lastUUID
	return w
}

// OnWarn sets a hook invoked the first time an append fails, so the host can
// route the alert into its own logging or monitoring. A nil hook (the default)
// reports through the standard logger. The hook runs on the writing goroutine
// and only once per Writer.
func (w *Writer) OnWarn(fn func(error)) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.onWarn = fn
}

// Err returns the first append error encountered, if any.
func (w *Writer) Err() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.err
}

// fail records an append error and reports whether it still needs announcing.
// Only the FIRST failure is announced: a full disk fails every subsequent
// append too, and a per-record log would be a storm. Later errors are still
// deduplicated into Err(). The returned hook is the host's alerting callback
// (nil = use the standard logger); the caller must invoke it AFTER releasing
// w.mu, so a hook that calls back into the Writer cannot deadlock. Caller must
// hold w.mu.
func (w *Writer) fail(err error) (announce bool, hook func(error)) {
	if w.err == nil {
		w.err = err
	}
	if w.warned {
		return false, nil
	}
	w.warned = true
	return true, w.onWarn
}

// report announces a transcript failure exactly once per Writer. A full disk
// would otherwise make the transcript freeze silently — the JSONL just stops
// growing — breaking the audit trail with no operational signal at all.
// path is passed in rather than read from w so this can run without w.mu held.
//
// F397 · 两种失败要分开报，不能都说「records are being dropped」。
//
// `Append` 有两个可能失败的阶段，语义不同：
//
//  1. w.Flush() 失败  → 字节没进内核，这条记录**确实丢了**
//  2. f.Sync() 失败   → 字节已在页缓存，这条记录**通常仍在**（除非随即断电/崩溃），
//     只是「落盘未被确认」
//
// 把 (2) 报成「records are being dropped」会误导运维去查「为什么记录少了」，
// 而真实风险是「最近的记录可能不持久」。
func report(path string, err error, hook func(error)) {
	if hook != nil {
		hook(err)
		return
	}
	if errors.Is(err, errSyncUnconfirmed) {
		log.Printf("transcript: 落盘未确认 — appending to %s: %v "+
			"(记录已写入页缓存，通常不会丢；若随即崩溃/断电则可能丢失最近一条)", path, err)
		return
	}
	log.Printf("transcript: AUDIT TRAIL HALTED — appending to %s fails, records are being dropped: %v "+
		"(this session is no longer being recorded)", path, err)
}

// errSyncUnconfirmed marks a failure from f.Sync() rather than from writing the
// bytes. See report for why the distinction matters operationally.
var errSyncUnconfirmed = errors.New("sync unconfirmed")

func (w *Writer) write(r Record) {
	w.mu.Lock()
	r.SessionID = w.sessionID
	r.AgentID = w.agentID
	r.IsSidechain = w.isSidechain
	r.UUID = newID()
	r.ParentUUID = w.last
	r.Timestamp = w.now().UTC().Format(time.RFC3339Nano)
	var err error
	if w.appendFn != nil {
		err = w.appendFn(w.path, r)
	} else {
		err = w.store.Append(w.path, r)
	}

	// R397 Q3 · Sync 失败 ≠ 写入失败，必须分开处理。
	//
	// `Append` 的 Flush 已成功时，这条记录的**字节确实在文件里**（只是落盘未确认）。
	// 如果这时不推进 `w.last`，下一条记录的 `parent_uuid` 就会**跳过它** ——
	// UUID 链与文件内容分叉，而「UUID 链与文件一致」正是 F395 赖以定性的不变量。
	//
	// 更要紧的是告警额度：`fail` 的 `warned` 是**一次性命额**，用来保证「磁盘满」
	// 这种持续故障只报一次。若一条低危的 sync 告警把它用掉，之后**真正的 Flush
	// 失败（字节真丢）就再也不会报** —— 与 F397 想达到的效果正好反向。
	//
	// 所以：sync 失败 → 仍然推进 last、仍然记入 w.err（可查询），但**不消耗 warned**。
	syncOnly := err != nil && errors.Is(err, errSyncUnconfirmed)
	if err == nil || syncOnly {
		w.last = r.UUID
	}

	announce := false
	var hook func(error)
	if err != nil {
		if syncOnly {
			// 低危：记进 w.err 供查询，但不抢占 warned 额度。
			if w.err == nil {
				w.err = err
			}
			// R399 · 独立的一次性命额。
			//
			// 持续性的 fsync 失败（坏盘，或 ENOSPC 在延迟分配下只在 fsync 才暴露）
			// 会**每条记录**都失败。没有这个开关就是 log storm —— 正是 `warned`
			// 注释里要防的形态。但也不能复用 `warned`：那会把额度让给低危事件，
			// 之后真正的 Flush 失败（字节真丢）就再也不会报。
			if !w.syncWarned {
				w.syncWarned = true
				announce = true
				hook = w.onWarn
			}
		} else {
			announce, hook = w.fail(err)
		}
	}
	path := w.path
	w.mu.Unlock()
	if announce {
		report(path, err, hook) // announced once, outside the lock
	}
}

// RecordMessage persists a conversation message. usage is attributed to this
// turn (zero for non-assistant messages).
func (w *Writer) RecordMessage(m llm.Message, usage llm.Usage) {
	rec := Record{Type: "message", Message: &m}
	if usage != (llm.Usage{}) {
		u := usage
		rec.Usage = &u
	}
	w.write(rec)
}

// RecordBoundary persists a compaction boundary for observability.
func (w *Writer) RecordBoundary(meta llm.BoundaryMeta) {
	m := meta
	w.write(Record{Type: "boundary", Boundary: &m})
}

// newID returns a random 128-bit hex identifier.
func newID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		// rand should never fail; fall back to a time-based id to stay unique-ish.
		return hex.EncodeToString([]byte(time.Now().UTC().Format(time.RFC3339Nano)))
	}
	return hex.EncodeToString(b[:])
}

// NewSessionID returns a fresh session identifier.
func NewSessionID() string { return newID() }

// NewAgentID returns a fresh subagent identifier.
func NewAgentID() string { return newID() }
