package noa

import "testing"

// scratch probe: is AlwaysProtectedTools matched case-sensitively while the
// configured patterns next to it are case-insensitive?
func TestR75ScratchProtectedCasePolicy(t *testing.T) {
	cfg := Config{}
	for _, name := range []string{"Compress", "compress", "COMPRESS"} {
		m := CoreMessage{ToolName: name}
		t.Logf("ToolName=%-9q IsMessageProtected=%v", name, IsMessageProtected(m, cfg))
	}
	t.Logf("AlwaysProtectedTools=%v (matched with slices.Contains = case-SENSITIVE)", AlwaysProtectedTools)
	t.Logf("MatchToolPattern(\"compress\",\"COMPRESS\")=%v (case-INSENSITIVE)", MatchToolPattern("compress", "COMPRESS"))
	t.Logf("IsNeverPreserveRecentTool(ToolName=\"read\")=%v (EqualFold)", IsNeverPreserveRecentTool(CoreMessage{ToolName: "read"}))
}
