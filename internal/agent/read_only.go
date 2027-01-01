package agent

import "context"

// ReadOnlyReviewAgent guarantees that Review and, when implemented,
// ReviewWithSchema honor WithReadOnlyReview even when unsafe agents are enabled.
// Adapters must retain session resume and exclude mutating tools.
type ReadOnlyReviewAgent interface {
	Agent
	// CheckReadOnlyReview returns nil when the installed CLI can enforce that,
	// or the reason it cannot.
	CheckReadOnlyReview(ctx context.Context) error
}

// WithReadOnlyReview forces repository inspection permissions for this invocation.
// It neither clears session IDs nor changes the process-wide unsafe setting.
// Callers must first check ReadOnlyReviewAgent; unsupported adapters must not run.
func WithReadOnlyReview(ctx context.Context) context.Context {
	return context.WithValue(ctx, planningContextKey{}, true)
}

func (*CodexAgent) CheckReadOnlyReview(context.Context) error  { return nil }
func (*ClaudeAgent) CheckReadOnlyReview(context.Context) error { return nil }
func (*PiAgent) CheckReadOnlyReview(context.Context) error     { return nil }
func (*OmpAgent) CheckReadOnlyReview(context.Context) error    { return nil }
func (*GrokAgent) CheckReadOnlyReview(context.Context) error   { return nil }
func (*TestAgent) CheckReadOnlyReview(context.Context) error   { return nil }

type planningContextKey struct{}

func planningReadOnly(ctx context.Context) bool {
	readOnly, _ := ctx.Value(planningContextKey{}).(bool)
	return readOnly
}

func effectiveAgentic(ctx context.Context, agentic bool) bool {
	return !planningReadOnly(ctx) && (agentic || AllowUnsafeAgents())
}
