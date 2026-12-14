package server

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/norma/llm"
)

// R147 asks the question the gates raise but do not answer: when an image is
// replaced in place by a TEXT block, is the resulting message still legal on each
// wire, and does the model learn that the pixels are missing?
//
// The three wires validate differently:
//   - Anthropic: a tool_result's content is an array of blocks; an image may
//     follow text freely. Passing turns on block order, failing ones on a
//     tool_result with no content or a role that lost all its blocks.
//   - OpenAI Chat Completions: a role:tool message content is a STRING only, so
//     images are re-attached as a separate user message. A replaced image must not
//     leave an empty tool message nor an empty user part array.
//   - Responses: function_call_output.Output is a string; images ride in a
//     following user item.
//
// So "it became a TextBlock" is not itself proof of validity — the proof is the
// marshalled body.

// -------------------- structural validators --------------------

// r147ValidateAnthropic checks the invariants Anthropic rejects a request for.
func r147ValidateAnthropic(t *testing.T, body []byte) []string {
	t.Helper()
	var req struct {
		Messages []struct {
			Role    string `json:"role"`
			Content []struct {
				Type      string          `json:"type"`
				Text      string          `json:"text"`
				ToolUseID string          `json:"tool_use_id"`
				Content   json.RawMessage `json:"content"`
			} `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return []string{"body is not valid JSON: " + err.Error()}
	}
	var bad []string
	for i, m := range req.Messages {
		if len(m.Content) == 0 {
			bad = append(bad, fmt.Sprintf("messages[%d].content is empty (Anthropic requires >=1 block)", i))
		}
		for j, b := range m.Content {
			if b.Type == "text" && b.Text == "" {
				bad = append(bad, fmt.Sprintf("messages[%d].content[%d] is an EMPTY text block", i, j))
			}
			if b.Type == "tool_result" {
				if len(b.Content) == 0 || string(b.Content) == "null" {
					// A string-form tool_result is legal; only null/absent is not.
					if len(b.Content) == 0 {
						bad = append(bad, fmt.Sprintf("messages[%d].content[%d] tool_result has no content", i, j))
					}
				}
			}
		}
	}
	return bad
}

// r147ValidateOpenAI checks the Chat Completions invariants.
func r147ValidateOpenAI(t *testing.T, body []byte) []string {
	t.Helper()
	var req struct {
		Messages []struct {
			Role       string          `json:"role"`
			Content    json.RawMessage `json:"content"`
			ToolCallID string          `json:"tool_call_id"`
			ToolCalls  []struct {
				ID string `json:"id"`
			} `json:"tool_calls"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return []string{"body is not valid JSON: " + err.Error()}
	}
	var bad []string
	answered := map[string]bool{}
	for _, m := range req.Messages {
		if m.Role == "tool" {
			answered[m.ToolCallID] = true
			if len(m.Content) == 0 || string(m.Content) == "null" {
				bad = append(bad, "role:tool message with null content")
			}
			var s string
			if err := json.Unmarshal(m.Content, &s); err == nil && s == "" {
				bad = append(bad, "role:tool message with EMPTY string content")
			}
		}
	}
	for i, m := range req.Messages {
		if m.Role != "assistant" {
			continue
		}
		for _, tc := range m.ToolCalls {
			if !answered[tc.ID] {
				bad = append(bad, fmt.Sprintf("messages[%d] tool_call %s has no role:tool answer", i, tc.ID))
			}
		}
	}
	// A user message whose content is an empty array or a null is a 400.
	for i, m := range req.Messages {
		if m.Role == "user" {
			if string(m.Content) == "null" || string(m.Content) == "[]" {
				bad = append(bad, fmt.Sprintf("messages[%d] user content is empty", i))
			}
		}
	}
	return bad
}

// r147ValidateResponses checks the Responses invariants.
func r147ValidateResponses(t *testing.T, body []byte) []string {
	t.Helper()
	var req struct {
		Input []struct {
			Type   string          `json:"type"`
			Role   string          `json:"role"`
			CallID string          `json:"call_id"`
			Output json.RawMessage `json:"output"`
			Text   string          `json:"text"`
			Content json.RawMessage `json:"content"`
		} `json:"input"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		return []string{"body is not valid JSON: " + err.Error()}
	}
	var bad []string
	answered := map[string]bool{}
	for _, it := range req.Input {
		if it.Type == "function_call_output" {
			answered[it.CallID] = true
			if string(it.Output) == "null" || len(it.Output) == 0 {
				bad = append(bad, "function_call_output with null output")
			}
		}
	}
	for _, it := range req.Input {
		if it.Type == "function_call" && !answered[it.CallID] {
			bad = append(bad, "function_call "+it.CallID+" has no function_call_output")
		}
	}
	return bad
}

// r147Validate picks the validator by the path the adapter posted to.
func r147Validate(t *testing.T, path string, body []byte) []string {
	t.Helper()
	switch {
	case strings.Contains(path, "responses"):
		return r147ValidateResponses(t, body)
	case strings.Contains(path, "chat/completions"):
		return r147ValidateOpenAI(t, body)
	default:
		return r147ValidateAnthropic(t, body)
	}
}

// -------------------- notice reachability --------------------

// r147NoticeReached asks whether the model can SEE that a picture is missing: the
// omission notice must appear as a text value somewhere in the body it receives.
func r147NoticeReached(body []byte, marker string) bool {
	for _, s := range r90FindStrings(body) {
		if strings.Contains(s, marker) {
			return true
		}
	}
	return false
}

// TestR147S7Structure runs the 21-image case on all three adapters and validates
// every request body each wire produced. This is the "does replacing an image with
// text break the message structure" measurement.
func TestR147S7Structure(t *testing.T) {
	dir := r147Assets(t)
	files := map[string][]byte{}
	order := make([]string, 0, 21)
	reads := make([]string, 0, 21)
	for i := 0; i < 21; i++ {
		n := fmt.Sprintf("n_%02d.jpg", i)
		b, err := os.ReadFile(filepath.Join(dir, n))
		if err != nil {
			t.Skip(err)
		}
		files[n] = b
		order = append(order, n)
		reads = append(reads, "uploads/"+n)
	}

	for _, format := range []llm.Format{llm.FormatAnthropic, llm.FormatOpenAI, llm.FormatOpenAIResponses} {
		t.Run(string(format), func(t *testing.T) {
			_, up := r147Drive(t, format, files, order, reads)
			total := 0
			badAll := []string{}
			for i := 0; i < up.n(); i++ {
				body := up.at(i)
				for _, b := range r147Validate(t, up.pathAt(i), body) {
					badAll = append(badAll, fmt.Sprintf("req#%d: %s", i, b))
				}
			}
			final := up.at(up.n() - 1)
			blobs := r147Blobs(t, final)
			total = len(blobs)
			notice := r147NoticeReached(final, "image not sent")
			// The notice must be visible in the request the model actually reads.
			// (Scanning a concatenation of all bodies is not valid JSON, so that
			// check would be a probe bug, not a finding — hence final-only.)
			noticeAny := notice
			if notice {
				t.Logf("R147 NOTICE %s: %s", format, r147NoticeText(final, "image not sent"))
			}
			// Consecutive text blocks: the replacement turns an image block into a
			// text block in place, so a tool_result can end up with two adjacent
			// text blocks. Learn whether that shape actually occurs.
			adj := r147AdjacentTextBlocks(t, up.pathAt(up.n()-1), final)
			t.Logf("R147 STRUCT|%-18s|requests=%d blobs_in_final=%d structure_violations=%d notice_in_final=%v notice_anywhere=%v adjacent_text_pairs=%d",
				format, up.n(), total, len(badAll), notice, noticeAny, adj)
			for _, b := range badAll {
				t.Errorf("R147 STRUCT %s: %s", format, b)
			}
			if !noticeAny {
				t.Errorf("R147 STRUCT %s: the omission notice never reached the upstream", format)
			}
		})
	}
}

// r147NoticeText returns the substring around marker, for the report.
func r147NoticeText(body []byte, marker string) string {
	for _, s := range r90FindStrings(body) {
		if i := strings.Index(s, marker); i >= 0 {
			a := i - 20
			if a < 0 {
				a = 0
			}
			b := i + 300
			if b > len(s) {
				b = len(s)
			}
			return strings.ReplaceAll(s[a:b], "\n", " ")
		}
	}
	return "(not found)"
}

// r147AdjacentTextBlocks counts runs of >=2 consecutive text blocks in the
// tool_result content of the final body — the shape a replacement creates.
func r147AdjacentTextBlocks(t *testing.T, path string, body []byte) int {
	t.Helper()
	var v any
	if err := json.Unmarshal(body, &v); err != nil {
		return -1
	}
	count := 0
	var walk func(any)
	walk = func(x any) {
		switch n := x.(type) {
		case map[string]any:
			for k, c := range n {
				if k == "content" {
					if arr, ok := c.([]any); ok {
						run := 0
						for _, e := range arr {
							if m, ok := e.(map[string]any); ok && m["type"] == "text" {
								run++
								if run == 2 {
									count++
								}
							} else {
								run = 0
							}
						}
					}
				}
				walk(c)
			}
		case []any:
			for _, c := range n {
				walk(c)
			}
		}
	}
	walk(v)
	return count
}

// TestR147AdapterParity drives ONE identical set of images through all three
// adapters and compares what each carried. A gate wired into two adapters but not
// the third would show up here as a count that differs.
func TestR147AdapterParity(t *testing.T) {
	dir := r147Assets(t)
	a, err := os.ReadFile(filepath.Join(dir, "img2mb_a.jpg"))
	if err != nil {
		t.Skip(err)
	}
	b, err := os.ReadFile(filepath.Join(dir, "img2mb_b.jpg"))
	if err != nil {
		t.Skip(err)
	}
	files := map[string][]byte{"a.jpg": a, "b.jpg": b}
	order := []string{"a.jpg", "b.jpg"}
	reads := []string{"uploads/a.jpg", "uploads/b.jpg"}

	results := map[string]int{}
	for _, format := range []llm.Format{llm.FormatAnthropic, llm.FormatOpenAI, llm.FormatOpenAIResponses} {
		_, up := r147Drive(t, format, files, order, reads)
		blobs := r147Blobs(t, up.at(up.n()-1))
		results[string(format)] = len(blobs)
		viol := r147Validate(t, up.pathAt(up.n()-1), up.at(up.n()-1))
		t.Logf("R147 PARITY|%-18s|blobs=%d violations=%d", format, len(blobs), len(viol))
		if len(viol) > 0 {
			t.Errorf("R147 PARITY %s structure: %v", format, viol)
		}
	}
	if results["anthropic"] != 2 || results["openai"] != 2 || results["openai-responses"] != 2 {
		t.Errorf("adapter parity broken: %v (want 2 on every wire)", results)
	}

	// Gemini is not a supported format at all — prove it rather than assume it.
	_, err = (agent.Config{Format: llm.Format("gemini"), BaseURL: "http://127.0.0.1:1",
		APIKey: "fake-key", Model: "m", Stream: false}).NewProvider()
	if err == nil {
		t.Errorf("a 'gemini' format was accepted — image gates may be bypassed on it")
	} else {
		t.Logf("R147 PARITY|gemini            |REJECTED at config: %v", err)
	}
}