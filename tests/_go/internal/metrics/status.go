package metrics

import "testing"

// TestInBandStatusDerivation pins the effective-status owner: a committed 2xx
// (or a typed 499) whose real outcome was carried in-band gets the canonical
// class-derived status, an exact status stamped by the relay wins, and every
// other record keeps the wire status as the whole truth.
func TestInBandStatusDerivation(t *testing.T) {
	cases := []struct {
		name   string
		status int
		typ    string
		code   string
		want   int
	}{
		{"clean 200", 200, "", "", 0},
		{"clean 201", 201, "", "", 0},
		{"provider upstream rate limit on 200", 200, "upstream_rate_limited", "upstream_rate_limited", 429},
		{"rate limit type on 200", 200, "rate_limit_error", "", 429},
		{"rate limit class on 201", 201, "resource_exhausted", "", 429},
		{"server error on 200", 200, "server_error", "", 502},
		// A 2xx envelope is classified as an upstream failure before the
		// transient ladder runs, so a timeout spelling inside a committed 200
		// displays the generic gateway status.
		{"timeout on 200", 200, "upstream_timeout", "", 502},
		{"client fault on 200", 200, "invalid_request_error", "", 400},
		{"local stream failure on 200", 200, "stream_read_error", "", 502},
		{"durable quota on 200", 200, "insufficient_quota", "", 429},
		{"typed 499 rate limit", 499, "rate_limit_error", "", 429},
		{"typed 499 server error", 499, "server_error", "", 502},
		{"plain 499 has no in-band status", 499, "", "", 0},
		{"real 429 is the whole truth", 429, "rate_limit_error", "", 0},
		{"real 500 is the whole truth", 500, "server_error", "", 0},
		{"transport failure has no status", 0, "upstream_unreachable", "", 0},
		{"304 is not a committed success", 304, "server_error", "", 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := Record{StatusCode: tc.status, ErrorType: tc.typ, ErrorCode: tc.code}
			FinalizeRecord(&r)
			if r.InBandStatus != tc.want {
				t.Fatalf("InBandStatus = %d, want %d", r.InBandStatus, tc.want)
			}
			if r.InBandStatus != 0 && r.ErrorType == "" {
				t.Fatalf("in-band status %d without a structured error type", r.InBandStatus)
			}
			wantEffective := tc.status
			if r.InBandStatus != 0 {
				wantEffective = r.InBandStatus
			}
			if got := r.EffectiveStatus(); got != wantEffective {
				t.Fatalf("EffectiveStatus = %d, want %d", got, wantEffective)
			}
		})
	}
}

// TestInBandStatusExactEvidenceWins pins the precedence between the two
// writers: the relay's observed upstream status is never re-derived from the
// class, even when the class would choose a different display code.
func TestInBandStatusExactEvidenceWins(t *testing.T) {
	r := Record{StatusCode: 200, InBandStatus: 503, ErrorType: "rate_limit_error"}
	FinalizeRecord(&r)
	if r.InBandStatus != 503 {
		t.Fatalf("InBandStatus = %d, want the exact observed 503", r.InBandStatus)
	}
	if got := r.EffectiveStatus(); got != 503 {
		t.Fatalf("EffectiveStatus = %d, want 503", got)
	}
}

// TestEffectiveStatusFallsBackToWire pins the zero case: a record that never
// had an in-band outcome displays its real HTTP status.
func TestEffectiveStatusFallsBackToWire(t *testing.T) {
	for _, status := range []int{0, 200, 429, 500} {
		r := Record{StatusCode: status}
		if got := r.EffectiveStatus(); got != status {
			t.Fatalf("EffectiveStatus(%d) = %d, want the wire status", status, got)
		}
	}
}
