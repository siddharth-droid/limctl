package claude

import "testing"

func TestBuildArgsPlacesDoubleDashBeforePrompt(t *testing.T) {
	args := BuildArgs(RunConfig{
		AllowedTools: "Read,Bash(python3 -m unittest*)",
		MaxTurns:     5,
		Prompt:       "Read src/calc.py",
	})
	n := len(args)
	if n < 3 || args[n-2] != "--" || args[n-1] != "Read src/calc.py" {
		t.Fatalf("expected args to end with [\"--\", prompt], got %q", args)
	}
}
