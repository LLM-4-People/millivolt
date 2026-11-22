package main

import (
	"context"
	"net/http"

	"github.com/LLM-4-People/millivolt/internal/mcp"
)

// internalMCPKey marks a request the in-process MCP transport synthesized.
// The mark is a context value, so an HTTP client cannot forge it with a
// header: only the transport that dispatches a tool's internal call through
// the proxy's own gate can set it.
type internalMCPKey struct{}

// markInternalMCP is used only by the in-process MCP transport.
func markInternalMCP(ctx context.Context) context.Context {
	return context.WithValue(ctx, internalMCPKey{}, true)
}

func isInternalMCP(ctx context.Context) bool {
	marked, _ := ctx.Value(internalMCPKey{}).(bool)
	return marked
}

// internalRouteScope maps one internal operator call to the capability set it
// requires. It is a thin read of the MCP capability owner's route table, the
// single source the tool-level boundary is derived from, so admission and
// registration cannot disagree. The selector is read from the request's own
// query through the same owner, so a bootstrap fields view or an explorer dim
// facet is enforced at the class that shape actually returns. Unknown routes,
// methods and selectors (and an ambiguous query) are unmapped and the gate
// denies them fail-closed rather than letting a scoped credential inherit a
// broader surface.
func internalRouteScope(r *http.Request) (mcp.CapabilitySet, bool) {
	route := mcp.Route(r.URL.Path)
	selector, ok := mcp.CallSelector(route, r.URL.RawQuery)
	if !ok {
		return nil, false
	}
	return mcp.RouteRequirement(r.Method, route, selector)
}
