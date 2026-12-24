package agent

import (
	"fmt"
	"strings"
	"testing"

	"go.kenn.io/roborev/internal/agent/launch"
)

// forgeCredentialTestEnv sets every forge credential plus a provider
// credential in the parent process so child environments can be inspected.
// forgeCredentialValues gives every stripped key a distinct sentinel value. It
// is derived from ForgeCredentialEnvKeys rather than hand-listed, so a key added
// to the strip list is automatically set in the test environment — otherwise an
// absent-key assertion would compare against a value nothing ever set and pass
// no matter what the strip does.
func forgeCredentialValues() map[string]string {
	values := make(map[string]string)
	for i, key := range launch.ForgeCredentialEnvKeys() {
		values[key] = fmt.Sprintf("secret-%s-%d", strings.ToLower(key), i)
	}
	return values
}

func forgeCredentialTestEnv(t *testing.T) {
	t.Helper()
	for key, value := range forgeCredentialValues() {
		t.Setenv(key, value)
	}
	// A provider credential, kept on purpose (see launch/forge_env.go).
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", "/run/secrets/sa.json")
}
