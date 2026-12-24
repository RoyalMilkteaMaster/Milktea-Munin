package environment

import (
	"os"
	"testing"

	"milktea-munin/tests/hosttrap"
)

func TestMain(m *testing.M) {
	trap := hosttrap.Set()
	windowsPowerShell = trap.PowerShell
	os.Exit(trap.Check(m.Run()))
}
