package storagetest

import (
	"fmt"
	"strings"
)

// SortDoc is a stored review document with findings of the given severities.
func SortDoc(severities ...string) string {
	findings := make([]string, len(severities))
	for i, severity := range severities {
		findings[i] = fmt.Sprintf(`{"severity":%q,"problem":"p","fix":"f","location":null}`, severity)
	}
	return `{"schema_version":2,"summary":"review","verdict":"fail","findings":[` + strings.Join(findings, ",") + `]}`
}
