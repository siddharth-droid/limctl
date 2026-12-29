package conversation

import (
	"os"
	"testing"

	"agent-supervisor/internal/realplaces"
)

func TestMain(m *testing.M) { os.Exit(realplaces.Tests(m.Run)) }
