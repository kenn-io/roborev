package cipoll

import (
	"fmt"
	"os"
	"testing"

	"go.kenn.io/roborev/internal/daemon/jobtest"
	"go.kenn.io/roborev/internal/testenv"
)

func TestMain(m *testing.M) {
	// Re-invoked as a fake `kata` binary by tests that copy the test
	// executable onto PATH as kata (see installFakeKata in
	// ci_poller_test.go) to prove kata content cannot reach CI prompts.
	if os.Getenv("ROBOREV_TEST_FAKE_KATA") == "1" {
		fmt.Println(`{"issues":[{"short_id":"abc4","title":"Leaked task","body":"Secret kata body."}]}`)
		os.Exit(0)
	}
	removeStub := jobtest.InstallStubReviewAgent()
	code := testenv.RunIsolatedMain(m)
	removeStub()
	os.Exit(code)
}
