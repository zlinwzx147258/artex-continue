package server

import (
	"context"
	"errors"
	"fmt"
	"log"
	"math"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/intercept"
	"github.com/Autumn-27/artex/panicsafe"
	"github.com/Autumn-27/artex/sidequestion"
	"github.com/Autumn-27/norma/llm"
)

const (
	maxConversationRequestBytes  = 64 << 10
	maxConversationAgentKeyRunes = 120
	maxConversationTitleRunes    = 200

	// perf #236: the transcript read endpoints took ?limit= from the query with no
	// upper bound (the db layer only floors limit<=0), and the ?since= tail used
	// max(limit, 1000), which raises the floor but lets a large limit through — so
	// one request could make the DB return and the server serialize an unbounded
	// number of activity rows. 200 is the history page size the UI asks for;
	// convActivityMaxLimit still leaves generous headroom for other callers.
	convActivityDefaultLimit = 200
	convActivityMaxLimit     = 2000
	convActivitySinceFloor   = 1000 // minimum tail size: a burst must never be dropped
	convActivitySinceMax     = 5000 // hard cap on that tail
)

func decodeConversationRequest(w http.ResponseWriter, r *http.Request, value any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, maxConversationRequestBytes)
	if err := decode(r, value); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeErr(w, http.StatusRequestEntityTooLarge, "请求正文过大")
		} else {
			writeErr(w, http.StatusBadRequest, err.Error())
		}
		return false
	}
	return true
}

// ---------- conversations (chat page) ----------
//
// A conversation is a ChatGPT-style thread bound to an agent key, independent of
// the pentest task graph. Turns run on ChatAgent; steps persist to
// conversation_activities and the browser POLLS ?since=cursor for live updates
// (no per-conversation SSE broadcaster needed).

type conversationListItem struct {
	*db.Conversation
	Running bool `json:"running"`
}

func (s *Server) pgListConversations(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	cs, err := pg.ListConversations()
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	items := make([]conversationListItem, 0, len(cs))
	s.chatMu.Lock()
	for _, c := range cs {
		items = append(items, conversationListItem{Conversation: c, Running: s.chatBusy[s.convBusyKey(c.ID)]})
	}
	s.chatMu.Unlock()
	writeJSON(w, 200, map[string]any{"conversations": items})
}

func (s *Server) pgCreateConversation(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	var req struct {
		AgentKey     string `json:"agent_key"`
		Title        string `json:"title"`
		LLMProfileID *int64 `json:"llm_profile_id"`
	}
	if !decodeConversationRequest(w, r, &req) {
		return
	}
	req.AgentKey = strings.TrimSpace(req.AgentKey)
	if req.AgentKey == "" {
		writeErr(w, 400, "agent_key 不能为空")
		return
	}
	if utf8.RuneCountInString(req.AgentKey) > maxConversationAgentKeyRunes {
		writeErr(w, 400, fmt.Sprintf("agent_key 最多 %d 个字符", maxConversationAgentKeyRunes))
		return
	}
	a, err := pg.GetAgentByKey(req.AgentKey)
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	if a == nil {
		writeErr(w, 404, "agent 不存在")
		return
	}
	if req.LLMProfileID != nil {
		if _, ok := s.loadProfileConfig(*req.LLMProfileID); !ok {
			writeErr(w, 400, "指定的 LLM 配置不存在或未设置 API Key")
			return
		}
	}
	title := strings.TrimSpace(req.Title)
	if title == "" {
		title = "新对话"
	}
	if utf8.RuneCountInString(title) > maxConversationTitleRunes {
		writeErr(w, 400, fmt.Sprintf("标题最多 %d 个字符", maxConversationTitleRunes))
		return
	}
	c, err := pg.CreateConversation(req.AgentKey, title, req.LLMProfileID)
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	writeJSON(w, 200, c)
}

func (s *Server) pgUpdateConversation(w http.ResponseWriter, r *http.Request) {
	pg, c, ok := s.convByID(w, r)
	if !ok {
		return
	}
	var req struct {
		LLMProfileID *int64 `json:"llm_profile_id"` // null clears the override
	}
	if !decodeConversationRequest(w, r, &req) {
		return
	}
	if req.LLMProfileID != nil {
		if _, ok := s.loadProfileConfig(*req.LLMProfileID); !ok {
			writeErr(w, 400, "指定的 LLM 配置不存在或未设置 API Key")
			return
		}
	}
	if err := pg.UpdateConversationProfile(c.ID, req.LLMProfileID); err != nil {
		writeStoreErr(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

// convByID resolves the {id} path value to a conversation (404 if absent).
func (s *Server) convByID(w http.ResponseWriter, r *http.Request) (*db.DB, *db.Conversation, bool) {
	pg := s.pg(w)
	if pg == nil {
		return nil, nil, false
	}
	id, ok := pathInt(r, "id")
	if !ok {
		writeErr(w, 400, "bad conversation id")
		return nil, nil, false
	}
	c, err := pg.GetConversation(id)
	if err != nil {
		writeStoreErr(w, err)
		return nil, nil, false
	}
	if c == nil {
		writeErr(w, 404, "conversation not found")
		return nil, nil, false
	}
	return pg, c, true
}

func (s *Server) pgRenameConversation(w http.ResponseWriter, r *http.Request) {
	pg, c, ok := s.convByID(w, r)
	if !ok {
		return
	}
	var req struct {
		Title  *string `json:"title"`
		Pinned *bool   `json:"pinned"`
	}
	if !decodeConversationRequest(w, r, &req) {
		return
	}
	if req.Title == nil && req.Pinned == nil {
		writeErr(w, 400, "至少需要提供 title 或 pinned")
		return
	}
	if req.Title != nil {
		title := strings.TrimSpace(*req.Title)
		if title == "" {
			writeErr(w, 400, "标题不能为空")
			return
		}
		if utf8.RuneCountInString(title) > maxConversationTitleRunes {
			writeErr(w, 400, fmt.Sprintf("标题最多 %d 个字符", maxConversationTitleRunes))
			return
		}
		req.Title = &title
	}
	updated, err := pg.UpdateConversation(c.ID, db.ConversationPatch{Title: req.Title, Pinned: req.Pinned})
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	if updated == nil {
		writeErr(w, 404, "conversation not found")
		return
	}
	writeJSON(w, 200, updated)
}

func (s *Server) pgDeleteConversation(w http.ResponseWriter, r *http.Request) {
	pg, c, ok := s.convByID(w, r)
	if !ok {
		return
	}
	s.cancelConversation(c.ID)
	s.cancelSideWhere(func(p sidequestion.Parent) bool { return p.ConversationID == c.ID })
	// R12/F20: the row was the only thing this path ever removed, so each thread's
	// append-only transcript (conv-<id>.jsonl + its subagent sidechains) leaked
	// forever. Stage the files first and purge them only after the row is gone.
	purge := s.beginConversationTranscriptPurge(r.Context(), c.ID)
	if purge != nil {
		defer purge.Rollback() // a no-op once Commit has run
	}
	if err := pg.DeleteConversation(c.ID); err != nil {
		writeStoreErr(w, err)
		return
	}
	purge.Commit()
	s.forgetSideWhere(func(k string) bool { return k == s.convBusyKey(c.ID) })
	writeJSON(w, 200, map[string]any{"deleted": c.ID})
}

const maxConversationDeleteBatch = 100

type conversationDeleteItem struct {
	ID    int64  `json:"id"`
	OK    bool   `json:"ok"`
	Error string `json:"error,omitempty"`
}

func (s *Server) cancelConversation(id int64) {
	busyKey := s.convBusyKey(id)
	s.chatMu.Lock()
	cancel := s.chatCancel[busyKey]
	s.chatMu.Unlock()
	if cancel != nil {
		cancel(agent.AbortChatStoppedByUser)
	}
}

// pgDeleteConversationsBatch deletes up to 100 selected conversations in one
// database statement. Missing ids are reported per item so a stale list does not
// hide what was actually removed.
func (s *Server) pgDeleteConversationsBatch(w http.ResponseWriter, r *http.Request) {
	pg := s.pg(w)
	if pg == nil {
		return
	}
	var request struct {
		IDs []int64 `json:"ids"`
	}
	if !decodeConversationRequest(w, r, &request) {
		return
	}
	ids := make([]int64, 0, len(request.IDs))
	seen := make(map[int64]struct{}, len(request.IDs))
	for _, id := range request.IDs {
		if id <= 0 {
			writeErr(w, http.StatusBadRequest, "对话 id 无效")
			return
		}
		if _, exists := seen[id]; exists {
			continue
		}
		seen[id] = struct{}{}
		ids = append(ids, id)
	}
	if len(ids) == 0 || len(ids) > maxConversationDeleteBatch {
		writeErr(w, http.StatusBadRequest, fmt.Sprintf("ids 数量必须为 1-%d", maxConversationDeleteBatch))
		return
	}
	for _, id := range ids {
		s.cancelConversation(id)
		s.cancelSideWhere(func(p sidequestion.Parent) bool { return p.ConversationID == id })
	}
	// The whole batch shares ONE drain deadline: 100 ids each waiting the full
	// per-conversation budget would hold an HTTP request for minutes. An id whose
	// turn is still running past the shared deadline simply keeps its transcript
	// (see beginConversationTranscriptPurge) and its row is deleted as before.
	drainCtx, cancelDrain := context.WithTimeout(r.Context(), conversationDeleteDrainTimeout)
	defer cancelDrain()
	purges := make(map[int64]*conversationTranscriptPurge, len(ids))
	for _, id := range ids {
		if p := s.beginConversationTranscriptPurge(drainCtx, id); p != nil {
			purges[id] = p
		}
	}
	// Every reservation taken above must be released on every exit path.
	defer func() {
		for _, p := range purges {
			p.Rollback() // a no-op once Commit has run
		}
	}()
	deleted, err := pg.DeleteConversations(ids)
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	deletedSet := make(map[int64]struct{}, len(deleted))
	deletedKeys := make(map[string]struct{}, len(deleted))
	for _, id := range deleted {
		deletedSet[id] = struct{}{}
		deletedKeys[s.convBusyKey(id)] = struct{}{}
	}
	if len(deletedKeys) > 0 {
		s.forgetSideWhere(func(k string) bool {
			_, ok := deletedKeys[k]
			return ok
		})
	}
	for id, p := range purges {
		if _, ok := deletedSet[id]; ok {
			p.Commit()
		}
	}
	items := make([]conversationDeleteItem, 0, len(ids))
	for _, id := range ids {
		_, ok := deletedSet[id]
		item := conversationDeleteItem{ID: id, OK: ok}
		if !ok {
			item.Error = "conversation not found"
		}
		items = append(items, item)
	}
	writeJSON(w, http.StatusOK, map[string]any{"items": items})
}

// convBusyKey is simultaneously the busy/cancel map key, the chat session id, and
// the transcript session id, so the name has one definition (convSessionID).
func (s *Server) convBusyKey(id int64) string { return convSessionID(id) }

// pgConversationMessages returns steps after ?since=cursor plus whether a turn is
// still running (so the client knows to keep polling). Same item shape as the task
// activity stream, so the frontend transcript renderer is reused verbatim.
func (s *Server) pgConversationMessages(w http.ResponseWriter, r *http.Request) {
	pg, c, ok := s.convByID(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	// Invalid or non-positive limit falls back to the default, bounded above by
	// convActivityMaxLimit so neither branch below can be driven unbounded.
	limit := atoiDefault(q.Get("limit"), convActivityDefaultLimit)
	if limit <= 0 {
		limit = convActivityDefaultLimit
	}
	limit = clampInt(limit, 1, convActivityMaxLimit)
	s.chatMu.Lock()
	running := s.chatBusy[s.convBusyKey(c.ID)]
	s.chatMu.Unlock()

	// Incremental tail: ?since=N returns steps after id N (ASC) — used by the live
	// poll and the post-send fetch. A generous cap so a burst is never dropped —
	// max(limit, 1000) kept as a FLOOR (the floor is what guards the burst), now
	// additionally capped at convActivitySinceMax so the tail is not unbounded.
	if sv := q.Get("since"); sv != "" {
		since, _ := strconv.ParseInt(sv, 10, 64)
		items, cursor, err := pg.ConvActivityList(c.ID, since, clampInt(max(limit, convActivitySinceFloor), 1, convActivitySinceMax))
		if err != nil {
			writeStoreErr(w, err)
			return
		}
		writeJSON(w, 200, map[string]any{"items": activityDTOs(items), "cursor": cursor, "running": running, "hasMore": false})
		return
	}

	// History page (reverse pagination): no ?since → the latest page; ?before=N →
	// the page of older steps ending before id N. hasMore lets the client stop
	// loading earlier history once the top of the thread is reached.
	before, _ := strconv.ParseInt(q.Get("before"), 10, 64)
	items, hasMore, err := pg.ConvActivityPage(c.ID, before, limit)
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	cursor := before
	if n := len(items); n > 0 {
		cursor = items[n-1].ID
	}
	writeJSON(w, 200, map[string]any{"items": activityDTOs(items), "cursor": cursor, "running": running, "hasMore": hasMore})
}

// pgConversationMsgDetail lazily returns one step's full detail blob.
func (s *Server) pgConversationMsgDetail(w http.ResponseWriter, r *http.Request) {
	pg, c, ok := s.convByID(w, r)
	if !ok {
		return
	}
	seq, ok := pathInt(r, "seq")
	if !ok {
		writeErr(w, 400, "bad seq")
		return
	}
	detail, err := pg.ConvActivityDetail(c.ID, seq)
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"detail": detail})
}

// pgStopConversation aborts the in-flight run for one conversation (manual stop —
// the run/stop button in the chat UI). It cancels only THIS session's agent run;
// the P3 trigger queue is untouched, so the agent's next queued fire still starts.
func (s *Server) pgStopConversation(w http.ResponseWriter, r *http.Request) {
	_, c, ok := s.convByID(w, r)
	if !ok {
		return
	}
	busyKey := s.convBusyKey(c.ID)
	s.chatMu.Lock()
	cancel := s.chatCancel[busyKey]
	s.chatMu.Unlock()
	if cancel == nil {
		writeJSON(w, 200, map[string]any{"status": "idle"}) // nothing running
		return
	}
	cancel(agent.AbortChatStoppedByUser)
	writeJSON(w, 200, map[string]any{"status": "stopping"})
}

// pgSendConversationMessage persists the human turn, then runs the agent in the
// background (steps stream to conversation_activities, polled by the client). One
// in-flight turn per conversation.
func (s *Server) pgSendConversationMessage(w http.ResponseWriter, r *http.Request) {
	pg, c, ok := s.convByID(w, r)
	if !ok {
		return
	}
	var req struct {
		Message     string           `json:"message"`
		Attachments []chatAttachment `json:"attachments,omitempty"` // 方式1 上传的文件(路径相对会话工作目录)
	}
	// Bounded like every other body in this file: bare decode() reads an unbounded
	// request, so a huge message/attachments array was buffered whole before the
	// mention/length checks below ever ran.
	if !decodeConversationRequest(w, r, &req) {
		return
	}
	msg := strings.TrimSpace(req.Message)
	if msg == "" && len(req.Attachments) == 0 {
		writeErr(w, 400, "消息不能为空")
		return
	}
	busyKey := s.convBusyKey(c.ID)
	baseDir := filepath.Join(s.m.dir, "sessions", busyKey)
	if len(req.Attachments) > 0 {
		if err := validateChatAttachments(req.Attachments, baseDir); err != nil {
			writeErr(w, 400, err.Error())
			return
		}
	}
	agentMessage, ok := s.prepareChatMentionMessage(r.Context(), w, msg)
	if !ok {
		return
	}
	// Same resolution as the background runner: honour the agent binding / this
	// conversation's chosen profile before falling back to the global config, so a
	// conversation that picked a valid LLM is not rejected just because no global
	// config is active.
	if s.resolveChatAgent(c) == nil {
		writeErr(w, 503, s.chatUnavailableReason())
		return
	}

	// Claim the busy slot and publish the run's cancel func in ONE critical section.
	// The cancel func used to be installed later, inside runConversation →
	// conversationRunContext, with several DB round-trips (Append/Rename/Touch) in
	// between: a DELETE or STOP arriving in that window saw busy=true and a nil
	// cancel, so DELETE removed the conversation and this request still started the
	// agent (tool side effects, activity writes into a deleted row) while STOP
	// reported "idle". claimConversationRun refuses the second caller instead of
	// overwriting the running turn's cancel func.
	ctx, cancel, ok := s.claimConversationRun(c.ID, busyKey)
	if !ok {
		writeErr(w, 409, "该会话正在处理上一条消息，请稍候")
		return
	}

	// persist + float the human turn; auto-title the thread from the first message.
	// Worker is the agent key (not "user") so the transcript stays a single lane
	// (no worker chips) — the kind='user' already right-aligns it as a human bubble.
	// With attachments, Detail carries {text, attachments} JSON so the transcript
	// renders attachment cards; without, Detail is the full text (Summary is truncated,
	// so the transcript lazy-loads Detail to show the message untruncated).
	ua := userActivityWithAttachments(c.AgentKey, msg, req.Attachments)
	ua.Summary = firstLine(msg, 200)
	if ua.Detail == "" {
		ua.Detail = msg
	}
	if _, err := pg.AppendConvActivity(c.ID, ua); err != nil {
		// The human turn is the core record of this round. Continuing after a failed
		// write left the client with a 202, a transcript missing the human turn and
		// agent steps running on context that never landed. Release the reservation
		// and answer 5xx so the caller can retry.
		log.Printf("[conv %d] append user msg failed: %v", c.ID, err)
		cancel(agent.AbortChatTurnFinished)
		s.chatMu.Lock()
		delete(s.chatBusy, busyKey)
		delete(s.chatCancel, busyKey)
		s.chatMu.Unlock()
		writeErr(w, 500, "保存消息失败")
		return
	}
	if c.Title == "" || c.Title == "新对话" {
		title := firstLine(msg, 40)
		if title == "" {
			title = "附件消息"
		}
		_ = pg.RenameConversation(c.ID, title)
	}
	_ = pg.TouchConversation(c.ID)

	// Append the uploaded files' ABSOLUTE paths so the ChatAgent opens them with its
	// Read/Bash tools. baseDir = the agent's per-session CWD (<workDir>/sessions/
	// conv-<id>/), matching chatUpload's landing dir and agent/chat.go's sessionWorkDir
	// — busyKey == convBusyKey(c.ID) == "conv-<id>" == that session id.
	//
	// F370 (R361 P0-1): the manifest is only the fallback now. The pictures themselves
	// ride on the run's context, so the adapters attach their pixels to the turn that
	// names them — the user's "发图" arrives as pixels instead of as a path plus a hope
	// that the model chooses to call Read. The vision capability gate (P0-2) decides
	// whether they are sent, and states the reason when they are not.
	imgs := turnImages(req.Attachments, baseDir)
	ctx = llm.WithTurnImages(ctx, imgs)
	// F378 (R377): label the run so the vision gate's log line can name WHICH turn it
	// belonged to, and which llm_profiles row the pixels were going to. The llm package
	// cannot import the host, so the labels ride the same run context the pictures do.
	ctx = llm.WithVisionScope(ctx, busyKey, s.visionProfileLabel(c))
	// R377's gap, host side: "the user attached 2 pictures but ZERO can travel" is
	// decided HERE (turnImages' per-picture gates: unsupported container, over the
	// byte/pixel cap, unreadable file), before the provider is ever called — so the
	// adapter has no pictures to report and would stay silent. One line closes that
	// hole; it fires only when the user actually attached something.
	visionLogHostTurn(busyKey, s.visionProfileLabel(c), len(req.Attachments), imgs)
	s.runConversationWithContext(ctx, cancel, c, composeAgentMessage(agentMessage, req.Attachments, baseDir), busyKey, msg)
	writeJSON(w, 202, map[string]any{"status": "accepted"})
}

// visionProfileLabel reports the llm_profiles row this conversation's turn resolves to,
// as a log/health-safe string ("3" or "" when the global config is used). Read from the
// same resolution the run itself uses, so the label cannot disagree with reality.
func (s *Server) visionProfileLabel(c *db.Conversation) string {
	if c == nil {
		return ""
	}
	if eff := s.effectiveProfileForAgent(c.AgentKey, c.LLMProfileID); eff != nil {
		return strconv.FormatInt(*eff, 10)
	}
	return ""
}

// visionLogHostTurn reports the host-side attach funnel: how many attachments the user
// sent and how many became carriable pictures. Silent when nothing was attached, so a
// text-only chat logs nothing at all.
//
// The "0 of N" case is the one this exists for: a picture the host could not prepare
// never reaches applyTurnImages, so without this line the operator would see a turn
// that quietly carried no pixels and no explanation anywhere.
func visionLogHostTurn(scope, profile string, attachedCount int, imgs []llm.TurnImage) {
	if attachedCount == 0 {
		return
	}
	deliverable, noted := 0, 0
	for _, img := range imgs {
		if img.Data != "" {
			deliverable++
		} else if img.Note != "" {
			noted++
		}
	}
	label := "scope=? "
	if scope != "" {
		label = "scope=" + scope + " "
	}
	if profile != "" {
		label += "profile=" + profile + " "
	}
	if deliverable == 0 {
		log.Printf("[vision] %s收到 %d 张附件，可直传 0 张（其余非图片或不可直传，已在清单里说明）",
			label, attachedCount)
		return
	}
	log.Printf("[vision] %s收到 %d 张附件，其中 %d 张已备好像素%s",
		label, attachedCount, deliverable, visionNotedSuffix(noted))
}

// visionNotedSuffix renders the "N pictures carry a refusal note" tail, or "".
func visionNotedSuffix(noted int) string {
	if noted == 0 {
		return ""
	}
	return "（另有 " + strconv.Itoa(noted) + " 张带拒绝说明，如超限/不可读）"
}

// runConversation runs ONE agent turn on a conversation in a background goroutine
// (each conversation is independent → parallel). Steps stream to
// conversation_activities. Shared by the chat HTTP handler and the P3 scheduler.
// busyKey clears when the run ends (best-effort in-flight marker).
func (s *Server) runConversation(c *db.Conversation, msg, busyKey string, userMessage ...string) {
	ctx, cancel := s.conversationRunContext(c.ID, busyKey)
	s.runConversationWithContext(ctx, cancel, c, msg, busyKey, userMessage...)
}

// runConversationWithContext starts the background turn on an ALREADY registered
// (ctx, cancel) pair. The chat handler registers both inside the busy-flag critical
// section (see its comment), so it must not register a second time here — this split
// exists only so that ordering can be preserved.
func (s *Server) runConversationWithContext(ctx context.Context, cancel context.CancelCauseFunc, c *db.Conversation, msg, busyKey string, userMessage ...string) {
	// Only the human-message handler supplies this field, before adding the
	// attachment manifest. Scheduler/retest prompts must not be labelled as users.
	if len(userMessage) == 1 {
		ctx = intercept.WithReviewContext(ctx, "", intercept.ReviewBackground{Source: intercept.BackgroundUserMessage, Text: userMessage[0]})
	}
	// net/http only recovers panics on the handler goroutine, never on ones started
	// here, so an unrecovered panic in the turn would take down the whole process.
	// Mirror runTriggeredRun: log and let the turn end (its own defers release the
	// busy/cancel entries) instead of crashing every other in-flight run.
	go func() {
		defer func() {
			if r := recover(); r != nil {
				log.Printf("[conv %d] run panicked: %v", c.ID, r)
			}
		}()
		s.runConversationTurn(ctx, cancel, c, msg, busyKey)
	}()
}

// runConversationSync runs ONE agent turn on a conversation and BLOCKS until the
// run ends (clearing busyKey). runConversation wraps it in a goroutine for the
// fire-and-forget chat path; the P3 trigger queue calls it directly so it can wait
// for completion before starting the next queued fire for the same agent.
//
// sourceTaskID is the task a trigger fire was raised for (0 when the trigger has no
// task, e.g. an interval fire). It is stamped onto the run's ctx together with the
// SessionID agent/chat.go attaches, because agent/chat.go only ever carries the chat
// session id — a task-scoped conversation would otherwise run with unknown
// attribution and be refused by attribution-checked tools (finding evidence writes).
// Only the task id rides in: the conversation carries no task/session link of its
// own, so the trigger that queued the fire is the only source of truth for it.
func (s *Server) runConversationSync(c *db.Conversation, msg, busyKey string, sourceTaskID int64) {
	ctx, cancel := s.conversationRunContext(c.ID, busyKey)
	if sourceTaskID > 0 {
		ctx = agent.WithRunInfo(ctx, agent.RunInfo{TaskID: sourceTaskID})
	}
	s.runConversationTurn(ctx, cancel, c, msg, busyKey)
}

// Register cancellation before returning 202, so an immediate stop/delete cannot
// miss a background goroutine which has not started yet.
func (s *Server) conversationRunContext(id int64, busyKey string) (context.Context, context.CancelCauseFunc) {
	// Per-run cancellable context so a manual stop (pgStopConversation) can abort
	// just this session. Registered under chatMu so the stop handler can find it.
	ctx, cancel := context.WithCancelCause(intercept.WithConvID(s.ctx, id))
	s.chatMu.Lock()
	s.chatCancel[busyKey] = cancel
	s.chatMu.Unlock()
	return ctx, cancel
}

// claimConversationRun atomically claims busyKey for a new turn AND publishes that
// turn's cancel func, so an immediate stop/delete can never observe "busy but not
// cancellable" (the window that let a DELETE remove the row while the run started
// anyway, and let a STOP report idle). Returns ok=false when the slot is already
// taken — the caller must answer 409 and must NOT overwrite chatCancel, which still
// belongs to the turn in flight.
func (s *Server) claimConversationRun(id int64, busyKey string) (context.Context, context.CancelCauseFunc, bool) {
	ctx, cancel := context.WithCancelCause(intercept.WithConvID(s.ctx, id))
	s.chatMu.Lock()
	defer s.chatMu.Unlock()
	if s.chatBusy[busyKey] {
		cancel(agent.AbortChatTurnFinished)
		return nil, nil, false
	}
	s.chatBusy[busyKey] = true
	s.chatCancel[busyKey] = cancel
	return ctx, cancel, true
}

func (s *Server) runConversationTurn(ctx context.Context, cancel context.CancelCauseFunc, c *db.Conversation, msg, busyKey string) {
	defer func() {
		cancel(agent.AbortChatTurnFinished)
		s.chatMu.Lock()
		delete(s.chatBusy, busyKey)
		delete(s.chatCancel, busyKey)
		s.chatMu.Unlock()
	}()
	// Only the first turn executes a historical retest. Follow-up conversation
	// turns may explain the sealed result; the result tool refuses to overwrite it.
	finishStatus, finishReason := "failed", "复测未能启动"
	if c.AgentKey == db.FindingRetestAgentKey {
		// Read without the run cancellation so an immediate stop still seals pending.
		r, err := s.m.pg.FindingRetestForConversation(context.Background(), c.ID)
		if err != nil {
			// The sealing defer below needs r.ID, which we do not have here. Seal by
			// conversation instead, otherwise the row stays 'pending' forever.
			log.Printf("[conv %d] load retest: %v", c.ID, err)
			if err := s.m.pg.FailPendingRetestForConversation(c.ID, "复测状态读取失败，请重新发起"); err != nil {
				log.Printf("[conv %d] seal retest: %v", c.ID, err)
			}
			return
		}
		if r != nil && r.Status == "pending" {
			claimed := true
			defer func() {
				if !claimed {
					return
				}
				if ctx.Err() != nil {
					finishStatus, finishReason = "stopped", "复测已停止或服务已关闭"
				}
				s.finishRetest(r.ID, finishStatus, finishReason)
			}()
			if ctx.Err() != nil {
				return
			}
			started, err := s.m.pg.StartFindingRetest(ctx, r.ID)
			if err != nil {
				finishReason = err.Error()
				return
			}
			if !started {
				claimed = false
				return
			}
		}
	}
	if ctx.Err() != nil {
		return
	}
	// precedence: the conversation agent's own binding → this conversation's pin → global.
	ca := s.resolveChatAgent(c)
	if ca == nil {
		finishReason = s.chatUnavailableReason()
		return
	}
	pg := s.m.pg
	maxTurns := s.agentMaxTurns(c.AgentKey)
	maxDuration := time.Duration(s.agentRunSeconds(c.AgentKey)) * time.Second
	webSearch := false
	if a, err := pg.GetAgentByKey(c.AgentKey); err == nil && a != nil {
		webSearch = a.WebSearch
	}
	sessionID := s.convBusyKey(c.ID) // "conv-<id>" transcript session
	emit := func(rec db.Activity) {
		if _, err := pg.AppendConvActivity(c.ID, rec); err != nil {
			log.Printf("[conv %d] append activity failed: %v", c.ID, err)
		}
	}
	// On a manual stop ctx is cancelled; Chat already emits a clean "已手动停止"
	// step, so skip the raw-error entry — only surface genuine failures.
	if _, err := ca.Chat(ctx, c.AgentKey, sessionID, msg, maxTurns, maxDuration, webSearch, emit); err != nil {
		finishReason = err.Error()
		if ctx.Err() == nil {
			// fix F98/R57-8: this entry is the user's ONLY channel for seeing why a
			// turn ended with no output — the step list is what the conversation page
			// renders, and nothing else records the cause. Discarding its error meant
			// a failed write produced exactly the misleading picture R57 describes:
			// 「对话结束、无输出」 with no error anywhere. Retry once (a single INSERT,
			// safe to replay), then record the failure on the conversation itself so
			// it survives the activity table being unwritable: the title suffix is
			// what the conversation list renders without touching that table.
			if werr := s.appendConvErrorStep(pg, c, db.Activity{Worker: c.AgentKey, Kind: "text", IsError: true,
				Summary: "（出错：" + err.Error() + "）", Detail: err.Error()}); werr != nil {
				s.markConversationTurnFailure(pg, c, fmt.Sprintf("运行失败且错误未能写入步骤记录(%v)：%s", werr, err.Error()))
			}
		}
	} else {
		finishStatus, finishReason = "completed", ""
	}
	_ = pg.TouchConversation(c.ID)
}

// appendConvErrorStep writes the "this turn failed" step that the conversation page
// renders, retrying once. fix F98/R57-8: the caller used to discard this INSERT's
// error, so a failed write left the user with「对话结束、无输出」and no cause
// anywhere — this step is the only channel that carries it.
func (s *Server) appendConvErrorStep(pg *db.DB, c *db.Conversation, rec db.Activity) error {
	var err error
	for attempt := 1; attempt <= 2; attempt++ {
		if _, err = pg.AppendConvActivity(c.ID, rec); err == nil {
			if attempt > 1 {
				log.Printf("[conv %d] 出错步骤第 %d 次重试写入成功", c.ID, attempt)
			}
			return nil
		}
		log.Printf("[conv %d] 出错步骤写入失败 (第 %d/2 次): %v", c.ID, attempt, err)
		if attempt < 2 {
			time.Sleep(25 * time.Millisecond)
		}
	}
	return err
}

// markConversationTurnFailure is the last-resort visibility path for a failed turn
// whose error step could not be persisted. It appends a short suffix to the thread
// title, which the conversation list renders WITHOUT reading the activity table —
// so the failure survives exactly the condition that caused it. It deliberately
// does not re-raise: the turn is already over, and a second DB write failing here
// must not mask the original error, which the caller has already logged.
func (s *Server) markConversationTurnFailure(pg *db.DB, c *db.Conversation, why string) {
	mark := "（异常）"
	if strings.Contains(c.Title, mark) {
		return // already flagged; do not grow the title on every failed turn
	}
	title := c.Title
	if strings.TrimSpace(title) == "" {
		title = "对话 #" + strconv.FormatInt(c.ID, 10)
	}
	patched := title + mark
	if _, err := pg.UpdateConversation(c.ID, db.ConversationPatch{Title: &patched}); err != nil {
		log.Printf("[conv %d] %s（会话标题标记亦写入失败: %v）", c.ID, why, err)
		return
	}
	log.Printf("[conv %d] %s；已在会话标题标记 %s", c.ID, why, mark)
}

// triggerBehavior is an agent's cached P3 trigger post-processing策略 (see the
// agents table trigger_* columns). Read once per fire in StartTriggeredRun so the
// pump never touches the DB while holding queueMu.
type triggerBehavior struct {
	runMode     string // serial | parallel
	mergeMode   string // by_task | all | none (serial 用;parallel 忽略,每条各自一个会话)
	maxParallel int    // parallel 用的每 agent 并发上限;<=0=不限
}

// readTriggerBehavior loads an agent's策略, falling back to safe defaults
// (serial / all / 5) on any error or unknown enum value.
func (s *Server) readTriggerBehavior(agentKey string) triggerBehavior {
	b := triggerBehavior{runMode: "serial", mergeMode: "all", maxParallel: 5}
	if s.m.pg == nil {
		return b
	}
	a, err := s.m.pg.GetAgentByKey(agentKey)
	if err != nil || a == nil {
		return b
	}
	if a.TriggerRunMode == "parallel" {
		b.runMode = "parallel"
	}
	switch a.TriggerMergeMode {
	case "by_task", "all", "none":
		b.mergeMode = a.TriggerMergeMode
	}
	b.maxParallel = a.TriggerMaxParallel
	return b
}

// StartTriggeredRun enqueues a P3 trigger fire for agentKey and pumps the queue. The
// agent's策略 decides concurrency + merge: serial → run one at a time (optionally
// merging by task / all / none); parallel → run each fire in its own concurrent
// conversation up to trigger_max_parallel. Distinct agents always run concurrently.
func (s *Server) StartTriggeredRun(agentKey, title, message string, taskID int64, mergeable bool, taskDesc, taskGoal string) {
	if s.m.pg == nil || s.chatAgentRef() == nil {
		return
	}
	cfg := s.readTriggerBehavior(agentKey) // DB read BEFORE the lock (never under queueMu)
	s.queueMu.Lock()
	s.triggerCfg[agentKey] = cfg
	s.triggerQ[agentKey] = append(s.triggerQ[agentKey], triggeredRun{agentKey: agentKey, title: title, message: message, taskID: taskID, taskDesc: taskDesc, taskGoal: taskGoal, mergeable: mergeable})
	s.pumpLocked(agentKey)
	s.queueMu.Unlock()
}

// pumpLocked launches queued fires for one agent up to its concurrency limit, then
// returns. Serial → limit 1; parallel → limit = maxParallel (<=0 → unlimited). Each
// launched run re-pumps on completion (runAndPump) to fill the freed slot. Caller
// holds queueMu.
func (s *Server) pumpLocked(agentKey string) {
	if s.ctx.Err() != nil {
		return
	}
	cfg := s.triggerCfg[agentKey]
	limit := 1
	if cfg.runMode == "parallel" {
		if cfg.maxParallel <= 0 {
			limit = math.MaxInt
		} else {
			limit = cfg.maxParallel
		}
	}
	for s.triggerActive[agentKey] < limit && len(s.triggerQ[agentKey]) > 0 {
		item := s.nextTriggerRun(agentKey, cfg)
		s.triggerActive[agentKey]++
		go s.runAndPump(agentKey, item)
	}
}

// runAndPump runs one fire to completion, then decrements the active counter and
// re-pumps to fill the freed slot (cleaning up the agent's maps when fully idle).
func (s *Server) runAndPump(agentKey string, item triggeredRun) {
	// R218: runTriggeredRun recovers a panic raised inside the RUN, but this
	// goroutine's own frames need a barrier too — and so does bookkeeping that must
	// survive a panic. Both are expressed as defers, in this order on purpose:
	//
	//	finishTriggerRun  registered FIRST → runs LAST
	//	recover           registered LAST  → runs FIRST (LIFO)
	//
	// Scope is CALL, not iteration: pumpLocked spawns one of these per fire, so a
	// goroutine that dies without decrementing leaves the agent a permanent phantom
	// slot (s.triggerActive never reaches 0 again) and every later fire for that
	// agent queues forever behind it. Moving the decrement into a defer is what makes
	// that impossible, and registering the recover before it is what keeps the panic
	// from killing the process it shares with every other agent.
	defer s.finishTriggerRun(agentKey)
	defer panicsafe.Recover("trigger-run")
	s.runTriggeredRun(item)
}

// finishTriggerRun is the queue bookkeeping runAndPump does after one fire, written
// as a defer so it also runs when the fire panicked (R218). Kept in its own function
// with the same lock discipline as before: queueMu is held across the map updates and
// pumpLocked, exactly as the straight-line version did, so the re-pump still cannot
// interleave with another pump.
func (s *Server) finishTriggerRun(agentKey string) {
	s.queueMu.Lock()
	defer s.queueMu.Unlock()
	s.triggerActive[agentKey]--
	if s.triggerActive[agentKey] <= 0 && len(s.triggerQ[agentKey]) == 0 {
		delete(s.triggerActive, agentKey)
		delete(s.triggerQ, agentKey)
		delete(s.triggerCfg, agentKey)
	} else {
		s.pumpLocked(agentKey)
	}
}

// nextTriggerRun pops the next run from the agent's queue per the merge mode:
//
//	parallel / none → one head item, no merge
//	by_task         → head + all queued same-task mergeable fires merged into one
//	all             → the ENTIRE queue merged into one run (regardless of task/type)
//
// Caller holds queueMu.
func (s *Server) nextTriggerRun(agentKey string, cfg triggerBehavior) triggeredRun {
	q := s.triggerQ[agentKey]
	if cfg.runMode == "parallel" || cfg.mergeMode == "none" {
		s.triggerQ[agentKey] = q[1:]
		return q[0]
	}
	if cfg.mergeMode == "all" {
		s.triggerQ[agentKey] = q[:0:0]
		return mergeAllRuns(q)
	}
	// by_task: head + same-task mergeable fires.
	head := q[0]
	if !head.mergeable || head.taskID == 0 {
		s.triggerQ[agentKey] = q[1:]
		return head
	}
	group := []triggeredRun{head}
	rest := q[:0:0] // keep non-matching items in order
	for _, it := range q[1:] {
		if it.mergeable && it.taskID == head.taskID {
			group = append(group, it)
		} else {
			rest = append(rest, it)
		}
	}
	s.triggerQ[agentKey] = rest
	return mergeTriggeredRuns(group)
}

// taskContextHeader renders a task's description/goal once. Same-task fires share
// this block, so the scheduler no longer repeats it per event (a long task goal
// times N fires was the dominant bloat). Returns "" for interval/none triggers
// (taskID==0, no task context). desc/goal are truncated to keep even a single copy
// bounded.
func taskContextHeader(taskID int64, desc, goal string) string {
	if desc == "" && goal == "" {
		// No task context to show (interval/none fire, or a merged run that already
		// embedded its per-task headers and cleared these fields).
		return ""
	}
	if goal != "" {
		return fmt.Sprintf("【任务 #%d %s（目标：%s）】", taskID, trunc(desc, 200), trunc(goal, 500))
	}
	return fmt.Sprintf("【任务 #%d %s】", taskID, trunc(desc, 200))
}

// finalTriggerMessage renders the message actually sent to the agent for a single
// (non-merged) fire: the task-context header (written once) followed by the event
// body. Merged runs embed their per-task headers inline and clear taskDesc/taskGoal,
// so this returns their message unchanged.
func finalTriggerMessage(item triggeredRun) string {
	if h := taskContextHeader(item.taskID, item.taskDesc, item.taskGoal); h != "" {
		return h + "\n" + item.message
	}
	return item.message
}

// mergeTriggeredRuns folds several same-task event fires into one run: the shared
// task-context header written ONCE, then each fire's event body, so the agent handles
// the task's burst in a single conversation without repeating the (possibly long)
// task description/goal per event.
func mergeTriggeredRuns(items []triggeredRun) triggeredRun {
	if len(items) == 1 {
		return items[0]
	}
	first := items[0]
	var b strings.Builder
	fmt.Fprintf(&b, "【本会话合并了任务 #%d 的 %d 条触发事件，请一并处理】\n", first.taskID, len(items))
	if h := taskContextHeader(first.taskID, first.taskDesc, first.taskGoal); h != "" {
		fmt.Fprintf(&b, "%s\n", h) // same task → task context appears once
	}
	for i, it := range items {
		fmt.Fprintf(&b, "\n── 触发 %d ──\n%s\n", i+1, it.message)
	}
	return triggeredRun{
		agentKey:  first.agentKey,
		title:     fmt.Sprintf("合并触发 · task#%d · %d 条", first.taskID, len(items)),
		message:   b.String(),
		taskID:    first.taskID,
		mergeable: true,
		// taskDesc/taskGoal left empty: header already embedded above.
	}
}

// mergeAllRuns folds the ENTIRE queued burst into one run (merge_mode='all'),
// regardless of type. Events are grouped by task (tasks in first-appearance order,
// events in their original order within a task), so each task's context header — and
// its possibly long description/goal — is written exactly ONCE even when fires from
// different tasks interleave in the queue. Cross-task chronology is not preserved
// (event bodies carry no timestamps, so per-task grouping reads better for the agent).
func mergeAllRuns(items []triggeredRun) triggeredRun {
	if len(items) == 1 {
		return items[0]
	}
	first := items[0]
	order := []int64{}
	groups := map[int64][]triggeredRun{}
	for _, it := range items {
		if _, seen := groups[it.taskID]; !seen {
			order = append(order, it.taskID)
		}
		groups[it.taskID] = append(groups[it.taskID], it)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "【本会话合并了队列中的 %d 条触发事件（共 %d 个任务），请一并处理】\n", len(items), len(order))
	seq := 0
	for _, tid := range order {
		g := groups[tid]
		if h := taskContextHeader(tid, g[0].taskDesc, g[0].taskGoal); h != "" {
			fmt.Fprintf(&b, "\n%s\n", h) // same task → context appears once, even if interleaved
		}
		for _, it := range g {
			seq++
			fmt.Fprintf(&b, "\n── 触发 %d（task#%d）──\n%s\n", seq, tid, it.message)
		}
	}
	return triggeredRun{
		agentKey:  first.agentKey,
		title:     fmt.Sprintf("合并触发 · 全部 · %d 条", len(items)),
		message:   b.String(),
		taskID:    first.taskID,
		mergeable: true,
		// taskDesc/taskGoal left empty: per-task headers already embedded above.
	}
}

// runTriggeredRun creates the conversation for one queued fire, records the human
// turn, and runs it synchronously (blocks until the run ends). recover keeps a
// panic from killing the drain loop and wedging the agent's queue. The fire's
// taskID travels into the run's ctx so a task-owned trigger run keeps its
// attribution (see runConversationSync); a taskless fire (taskID==0) keeps none.
func (s *Server) runTriggeredRun(item triggeredRun) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("[trigger] run for %s panicked: %v", item.agentKey, r)
		}
	}()
	pg := s.m.pg
	c, err := pg.CreateConversation(item.agentKey, firstLine(item.title, 60), nil)
	if err != nil {
		log.Printf("[trigger] create conversation for %s failed: %v", item.agentKey, err)
		return
	}
	msg := finalTriggerMessage(item) // prepend the task-context header for single (non-merged) fires
	if _, err := pg.AppendConvActivity(c.ID, db.Activity{Worker: item.agentKey, Kind: "user", Summary: firstLine(msg, 200), Detail: msg}); err != nil {
		log.Printf("[trigger] append msg failed: %v", err)
	}
	busyKey := s.convBusyKey(c.ID)
	ctx, cancel, claimed := s.claimConversationRun(c.ID, busyKey)
	if !claimed {
		log.Printf("[trigger] conversation %d already busy; skipping duplicate launch", c.ID)
		return
	}
	if item.taskID > 0 {
		ctx = agent.WithRunInfo(ctx, agent.RunInfo{TaskID: item.taskID})
	}
	s.runConversationTurn(ctx, cancel, c, msg, busyKey)
}

// firstLine returns a single-line, length-capped preview (shared with summaries).
func firstLine(s string, max int) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexAny(s, "\r\n"); i >= 0 {
		s = s[:i]
	}
	if len([]rune(s)) > max {
		s = string([]rune(s)[:max]) + "…"
	}
	return s
}
