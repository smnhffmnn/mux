package tools

import "testing"

func TestDateTime_Access(t *testing.T) {
	requireAccess(t, []ToolDef{DateTimeTool})
}
