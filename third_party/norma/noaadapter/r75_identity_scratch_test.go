package noaadapter

import (
	"testing"

	"github.com/Autumn-27/norma/noa"
)

// scratch probe: does the "|"-joined seed make two DIFFERENT messages hash the same?
func TestR75ScratchSeedCollision(t *testing.T) {
	a := DeriveMessageID(noa.RoleAssistant, noa.CTToolResult, "X", "a", "B|C")
	b := DeriveMessageID(noa.RoleAssistant, noa.CTToolResult, "X", "a|B", "C")
	t.Logf("(toolCallID=a,      toolName=B|C) -> %s", a)
	t.Logf("(toolCallID=a|B,    toolName=C  ) -> %s", b)
	if a == b {
		t.Logf("CONFIRMED: two distinct (toolCallID, toolName) pairs collide on one id")
	} else {
		t.Logf("NOT CONFIRMED")
	}
}
