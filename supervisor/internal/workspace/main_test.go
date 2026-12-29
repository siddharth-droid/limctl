package workspace

import (
	"os"
	"testing"

	"agent-supervisor/internal/realplaces"
)

func TestMain(m *testing.M) { os.Exit(realplaces.Tests(m.Run)) }
