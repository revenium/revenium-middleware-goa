package revenium

import (
	"context"
	"slices"
	"sync"

	"github.com/google/uuid"

	"goa.design/goa-ai/runtime/agent/model"
)

type sharedCallKey struct{}

// sharedCall is a model call as one recorder sees it. Nested MeteringPlanners
// each see the same call, so a recorder looks at the calls made inside its own
// and takes the ID of the one that is the same call. The inner call may still
// be open: its ID is then chosen early, and if it is recorded when it closes it
// sends that ID, unless it is refused first.
type sharedCall struct {
	plannerID string

	// Lock order: outer, then inner.
	mu         sync.Mutex
	inner      []*sharedCall
	openStream bool
	counted    bool
	usage      model.TokenUsage
	refusal    error
	id         string
}

func withSharedCall(ctx context.Context, plannerID string) (context.Context, *sharedCall) {
	call := &sharedCall{plannerID: plannerID}
	outer, _ := ctx.Value(sharedCallKey{}).(*sharedCall)
	if tc := GetTraceContext(ctx); tc != nil {
		if outer == nil {
			outer = tc.call
		}
		own := *tc
		own.call = call
		ctx = context.WithValue(ctx, contextKey{}, &own)
	}
	if outer != nil {
		outer.addInner(call)
	}
	return context.WithValue(ctx, sharedCallKey{}, call), call
}

func withoutSharedCall(ctx context.Context) context.Context {
	return context.WithValue(ctx, sharedCallKey{}, (*sharedCall)(nil))
}

func (c *sharedCall) addInner(call *sharedCall) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.inner = append(c.inner, call)
}

func (c *sharedCall) setOpenStream(open bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.openStream = open
}

// observe notes the counts, and the refusal if there is one, as soon as they
// are known. For a stream that is before it closes. An outer call may have taken
// the ID of a call that is refused only later, so the first refusal drops it.
func (c *sharedCall) observe(usage model.TokenUsage, refusal error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if refusal != nil && c.refusal == nil {
		c.id = ""
	}
	c.usage, c.refusal, c.counted = usage, refusal, true
}

// transactionID chooses the call's ID and keeps it, unless the call is refused
// afterwards. Then it is chosen again.
func (c *sharedCall) transactionID() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.id == "" {
		c.id = c.chooseID()
	}
	return c.id
}

func (c *sharedCall) chooseID() string {
	if same := c.sameInnerCall(); same != nil {
		return same.transactionID()
	}
	if c.refusal == nil && c.plannerID != "" {
		return c.plannerID
	}
	return uuid.New().String()
}

func (c *sharedCall) sameInnerCall() *sharedCall {
	for _, inner := range slices.Backward(c.inner) {
		if inner.hasResult(c.usage, c.refusal) {
			return inner
		}
	}
	if c.refusal != nil {
		return nil
	}
	for _, inner := range slices.Backward(c.inner) {
		if inner.mayStillCount() {
			return inner
		}
	}
	return nil
}

// hasResult reports whether an outer call with this result is this call.
// Successful calls match without comparing counts, because code between two
// recorders may change them.
func (c *sharedCall) hasResult(usage model.TokenUsage, refusal error) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	switch {
	case !c.counted:
		return false
	case c.refusal != nil:
		return refusal != nil && countsCarrier(refusal) == countsCarrier(c.refusal) &&
			sameCounts(c.usage, usage)
	case refusal != nil:
		return sameCounts(c.usage, usage)
	default:
		return true
	}
}

func (c *sharedCall) mayStillCount() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.openStream && !c.counted
}

// countsCarrier returns the innermost error that has counts, found in the order
// model.UsageFromError looks. A recorded refusal always has counts, and only
// goa-ai's own errors hold them. Those are pointers, normally made for one call,
// so the result is safe to compare.
func countsCarrier(err error) error {
	for _, cause := range directCauses(err) {
		if model.UsageFromError(cause) != nil {
			return countsCarrier(cause)
		}
	}
	return err
}

func directCauses(err error) []error {
	switch wrapper := err.(type) {
	case interface{ Unwrap() error }:
		return []error{wrapper.Unwrap()}
	case interface{ Unwrap() []error }:
		return wrapper.Unwrap()
	default:
		return nil
	}
}

func sameCounts(a, b model.TokenUsage) bool {
	return a.InputTokens == b.InputTokens && a.OutputTokens == b.OutputTokens &&
		a.CacheReadTokens == b.CacheReadTokens && a.CacheWriteTokens == b.CacheWriteTokens
}
