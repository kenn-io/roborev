package workerpool

// SetTestClassifierVerdict overrides the classifier result for tests.
// Call with yes=false and reason="" to clear the override.
//
// This helper lives in a _test.go file so it is only compiled into the
// test binary. Production builds do not expose a setter for the
// TestClassifierVerdict hook, so in-process agents or external
// integrations cannot bypass the configured classifier and force an
// auto-design routing decision.
func SetTestClassifierVerdict(yes bool, reason string) {
	TestClassifierVerdict.Mu.Lock()
	defer TestClassifierVerdict.Mu.Unlock()
	TestClassifierVerdict.Set = reason != "" || yes
	TestClassifierVerdict.Yes = yes
	TestClassifierVerdict.Reason = reason
}
