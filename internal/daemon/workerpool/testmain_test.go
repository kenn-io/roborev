package workerpool

import (
	"os"
	"testing"

	"go.kenn.io/roborev/internal/daemon/jobtest"
	"go.kenn.io/roborev/internal/testenv"
)

func TestMain(m *testing.M) {
	removeStub := jobtest.InstallStubReviewAgent()
	code := testenv.RunIsolatedMain(m)
	removeStub()
	os.Exit(code)
}
