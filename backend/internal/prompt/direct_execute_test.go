package prompt

import (
	"strings"
	"testing"
)

// TestDirectExecuteBlock pins the three load-bearing clauses of the
// direct-execute contract. Each one corresponds to a failure observed on
// req_69bf9e3fc3b6c0bb: a plan-shaped output, a tree-mutating attempt, and
// a one-line final message that finalizeArchitectRun rejects.
func TestDirectExecuteBlock(t *testing.T) {
	b := DirectExecuteBlock()
	if b == "" {
		t.Fatal("DirectExecuteBlock() = \"\"")
	}
	for _, want := range []string{
		"直接执行",
		"技术方案",
		"ExitPlanMode",
		"Markdown 报告",
	} {
		if !strings.Contains(b, want) {
			t.Errorf("DirectExecuteBlock() must mention %q, got:\n%s", want, b)
		}
	}
	// The block must not re-introduce the architect persona or the plan
	// contract it exists to replace.
	for _, banned := range []string{"架构师", "请先复述", "输出图示（Mermaid）"} {
		if strings.Contains(b, banned) {
			t.Errorf("DirectExecuteBlock() must NOT mention %q, got:\n%s", banned, b)
		}
	}
}
