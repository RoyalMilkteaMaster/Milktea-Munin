package codex

import (
	"os"
	"testing"

	"milktea-munin/tests/hosttrap"
)

func TestMain(m *testing.M) {
	trap := hosttrap.Set()
	SystemSkills = trap.SystemSkills
	os.Exit(trap.Check(m.Run()))
}
