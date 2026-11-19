// Package conformance is the shared ABI v1 behavior suite every demo guest
// imports. It drives neutral events through a guest against the recording
// mock host and reports one failure per violated contract case. The suite
// asserts tolerance and bounds, never product semantics, so any guest can
// run it unchanged.
package conformance

import (
	"fmt"

	v1 "github.com/LLM-4-People/millivolt/sdk/abi/v1"
	"github.com/LLM-4-People/millivolt/sdk/guest/go"
	"github.com/LLM-4-People/millivolt/sdk/mock"
)

// Failure names one violated contract case.
type Failure struct {
	Case   string
	Detail string
}

// NeutralRecord is the fixture record the suite delivers: no provider
// vocabulary, no product labels.
func NeutralRecord(seq uint64) v1.Event {
	return v1.Event{
		Type: v1.EventRequestRecorded,
		Seq:  seq,
		Record: &v1.Record{
			ID:           fmt.Sprintf("req-%d", seq),
			Start:        "2026-01-01T00:00:00Z",
			Status:       200,
			Provider:     "example.test",
			Model:        "model-a",
			Client:       "client-a",
			DurationMs:   10,
			InputTokens:  100,
			OutputTokens: 20,
		},
	}
}

// Run exercises one guest through every contract case and returns the
// failures. The factory receives the suite's recording host, so the guest's
// observations and fetches cross the same boundary the assertions read. An
// empty result means the guest honors the ABI v1 contract.
func Run(factory func(guest.Host) guest.Guest) []Failure {
	var failures []Failure
	fail := func(name, format string, args ...any) {
		failures = append(failures, Failure{Case: name, Detail: fmt.Sprintf(format, args...)})
	}

	host := mock.New(v1.Capabilities...)
	g := factory(host)
	if g == nil {
		return []Failure{{Case: "factory", Detail: "factory returned a nil guest"}}
	}
	if err := g.Init(); err != nil {
		fail("init", "Init returned %v", err)
	}

	cases := []struct {
		name  string
		event v1.Event
	}{
		{"handle_record", NeutralRecord(1)},
		{"nil_record", v1.Event{Type: v1.EventRequestRecorded, Seq: 2}},
		{"unknown_event", v1.Event{Type: "conformance.unknown", Seq: 3}},
	}
	for _, tc := range cases {
		host.BeginCall()
		if _, err := guest.Run(g, host, tc.event); err != nil {
			fail(tc.name, "Run returned %v", err)
		}
	}

	// A long call sequence must stay inside the per-call log budget and the
	// per-instance metric-name budget; the mock denies any excess.
	for seq := 4; seq < 74; seq++ {
		host.BeginCall()
		if _, err := guest.Run(g, host, NeutralRecord(uint64(seq))); err != nil {
			fail("repeat_calls", "call %d returned %v", seq, err)
			break
		}
	}
	if denials := host.Denials(); len(denials) > 0 {
		fail("bounds", "fully capable host denied %d calls: %v", len(denials), denials)
	}
	for _, out := range host.Outputs() {
		if err := guest.ValidateOutput(&out); err != nil {
			fail("output_bounds", "accepted output violates bounds: %v", err)
		}
	}

	// With no capabilities granted every host call is denied; a fresh guest
	// wired to the denying host must still handle events without error.
	denied := mock.New()
	deniedGuest := factory(denied)
	if deniedGuest == nil {
		fail("capability_denial", "factory returned a nil guest for the denying host")
	} else {
		if err := deniedGuest.Init(); err != nil {
			fail("capability_denial", "Init with a denying host returned %v", err)
		}
		for _, event := range []v1.Event{NeutralRecord(100), {Type: v1.EventRequestRecorded, Seq: 101}} {
			denied.BeginCall()
			if _, err := guest.Run(deniedGuest, denied, event); err != nil {
				fail("capability_denial", "Run with a denying host returned %v", err)
			}
		}
		if err := deniedGuest.Shutdown(); err != nil {
			fail("capability_denial", "Shutdown with a denying host returned %v", err)
		}
	}

	if err := g.Shutdown(); err != nil {
		fail("shutdown", "Shutdown returned %v", err)
	}
	return failures
}
