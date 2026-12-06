package web

import (
	"net/http"
	"testing"
	"time"

	"github.com/LLM-4-People/millivolt/internal/metrics"
)

// TestInBandStatusDrivesDisplayedScope pins the effective-status contract
// across the durable log page, the chart and the explorer: a committed 200
// whose real outcome was an in-band rate limit is selected by s=429 and its
// status facet is 4xx, while s=200 and the 2xx facet keep only the clean
// success. The record's own status_code stays 200 so the wire fact survives
// in the API payload.
func TestInBandStatusDrivesDisplayedScope(t *testing.T) {
	s := testStoreWithQueryTimeout(t, 5*time.Second)
	start := time.UnixMilli(1_800_000_000_000)
	s.Record(&metrics.Record{
		ID: "inband-429", Provider: "p", Client: "c", Model: "m", KeyHash: "k",
		StatusCode: 200, InBandStatus: 429,
		ErrorType: "upstream_rate_limited", ErrorCode: "upstream_rate_limited",
		ErrorMsg: "rate limited by the upstream account",
		Start:    start,
	})
	s.Record(&metrics.Record{
		ID: "clean-200", Provider: "p", Client: "c", Model: "m", KeyHash: "k",
		StatusCode: 200, Start: start.Add(time.Second),
	})
	if err := s.Flush(); err != nil {
		t.Fatal(err)
	}
	waitTotals(t, s, 2)

	if ids := logIDs(t, s, "/metrics/agg/log?limit=10&s=429"); len(ids) != 1 || ids[0] != "inband-429" {
		t.Fatalf("log s=429 ids = %v, want only inband-429", ids)
	}
	if ids := logIDs(t, s, "/metrics/agg/log?limit=10&s=200"); len(ids) != 1 || ids[0] != "clean-200" {
		t.Fatalf("log s=200 ids = %v, want only clean-200", ids)
	}

	for _, spelling := range []string{"429", "0429", "%2B429"} {
		if got := chartRequests(t, s, "/metrics/agg/chart?window=all&s="+spelling); got != 1 {
			t.Fatalf("chart s=%s requests = %d, want 1", spelling, got)
		}
		if got := explorerMatches(t, s, "/metrics/agg/explorer?dim=client&s="+spelling); got != 1 {
			t.Fatalf("explorer s=%s matches = %d, want 1", spelling, got)
		}
	}
	if got := explorerMatches(t, s, "/metrics/agg/explorer?dim=client&f=status:4xx"); got != 1 {
		t.Fatalf("explorer status:4xx matches = %d, want the in-band row", got)
	}
	if got := explorerMatches(t, s, "/metrics/agg/explorer?dim=client&f=status:2xx"); got != 1 {
		t.Fatalf("explorer status:2xx matches = %d, want only the clean row", got)
	}

	p := get(t, http.HandlerFunc(NewAggAPI(metrics.NewBuffer(8), s, 5*time.Second).HandleLogPage),
		"/metrics/agg/log?limit=10")
	var found bool
	for _, raw := range p["records"].([]any) {
		rec := raw.(map[string]any)
		if rec["id"] != "inband-429" {
			continue
		}
		found = true
		if rec["status_code"] != float64(200) {
			t.Fatalf("wire status = %v, want 200", rec["status_code"])
		}
		if rec["in_band_status"] != float64(429) {
			t.Fatalf("in-band status = %v, want 429", rec["in_band_status"])
		}
	}
	if !found {
		t.Fatalf("durable page omitted the in-band record: %+v", p["records"])
	}
}
