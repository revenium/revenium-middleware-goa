package revenium

import (
	"context"

	"github.com/google/uuid"
)

type contextKey struct{}

// TraceContext carries correlation and metering metadata through context.
type TraceContext struct {
	// TraceID groups the calls of a run with those of the agents it calls.
	TraceID string

	// TraceName is a human-readable trace name.
	TraceName string

	// TraceType classifies the trace (e.g., "agent", "tool").
	TraceType string

	// TransactionID is the run ID in a context made by MeteringPlanner, and each
	// recorded call then gets an ID of its own. Any other ID set here is normally
	// sent as the ID of the call made with this context. A call sent as failed
	// normally gets a new one.
	TransactionID string

	// ParentTxnID is the ID of a model call made by the parent run, if one is
	// known.
	ParentTxnID string

	// Squad is the agent group identifier.
	Squad string

	// call is the model call this context was made for, if any. It is kept here so
	// that code which copies the TraceContext into a new context keeps it.
	call *sharedCall
}

// WithTraceContext stores a TraceContext in the context.
// A shallow copy is made to avoid mutating the input struct.
func WithTraceContext(ctx context.Context, tc *TraceContext) context.Context {
	if tc == nil {
		tc = &TraceContext{}
	}
	// Create a shallow copy to avoid mutating the caller's struct
	tcCopy := *tc
	if tcCopy.TraceID == "" {
		tcCopy.TraceID = uuid.New().String()
	}
	return context.WithValue(ctx, contextKey{}, &tcCopy)
}

// GetTraceContext retrieves the TraceContext from the context, or nil if not set.
func GetTraceContext(ctx context.Context) *TraceContext {
	tc, _ := ctx.Value(contextKey{}).(*TraceContext)
	return tc
}
