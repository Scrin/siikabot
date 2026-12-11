package llmtools

import (
	"testing"

	"github.com/Scrin/siikabot/calculate"
	"github.com/Scrin/siikabot/testutil/dbtest"
)

func TestMain(m *testing.M) {
	// The calculate tool runs each program in a child process of the binary running it: here, the tests'
	if calculate.IsChild() {
		calculate.RunChild()
	}
	dbtest.Main(m)
}
