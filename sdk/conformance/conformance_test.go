package conformance

import (
	"errors"
	"testing"

	v1 "github.com/LLM-4-People/millivolt/sdk/abi/v1"
	"github.com/LLM-4-People/millivolt/sdk/guest/go"
)

// referenceGuest is a minimal well-behaved guest: it counts records, emits
// one bounded observation and one log line per record, publishes one bounded
// panel, and tolerates everything else.
type referenceGuest struct {
	host  guest.Host
	count int
}

func (g *referenceGuest) Init() error     { return nil }
func (g *referenceGuest) Shutdown() error { return nil }

func (g *referenceGuest) Handle(event v1.Event) (*v1.Output, error) {
	out := &v1.Output{}
	if event.Type != v1.EventRequestRecorded || event.Record == nil {
		return out, nil
	}
	g.count++
	if g.host != nil {
		g.host.Log("reference: record counted")
		g.host.EmitMetric("reference.count", float64(g.count))
	}
	out.Panels = []v1.UIPanel{{ID: "reference", Title: "Reference", Data: map[string]string{
		"status": "ok",
	}}}
	return out, nil
}

func referenceFactory(h guest.Host) guest.Guest { return &referenceGuest{host: h} }

func TestReferenceGuestPasses(t *testing.T) {
	failures := Run(referenceFactory)
	if len(failures) != 0 {
		t.Fatalf("reference guest failed: %+v", failures)
	}
}

// guestFunc adapts a Handle function to the Guest lifecycle.
type guestFunc func(v1.Event) (*v1.Output, error)

func (f guestFunc) Init() error                           { return nil }
func (f guestFunc) Shutdown() error                       { return nil }
func (f guestFunc) Handle(e v1.Event) (*v1.Output, error) { return f(e) }

var errUnknown = errors.New("unknown event")

// TestSuiteCatchesViolations proves the suite is not vacuous: each violating
// guest must produce a failure in the case that observes the violation.
func TestSuiteCatchesViolations(t *testing.T) {
	cases := []struct {
		name    string
		factory func(guest.Host) guest.Guest
		want    string
	}{
		{
			name: "nil_output",
			factory: func(guest.Host) guest.Guest {
				return guestFunc(func(v1.Event) (*v1.Output, error) { return nil, nil })
			},
			want: "handle_record",
		},
		{
			name: "error_on_unknown",
			factory: func(guest.Host) guest.Guest {
				return guestFunc(func(event v1.Event) (*v1.Output, error) {
					if event.Type != v1.EventRequestRecorded {
						return nil, errUnknown
					}
					return &v1.Output{}, nil
				})
			},
			want: "unknown_event",
		},
		{
			name: "over_cap_panel",
			factory: func(guest.Host) guest.Guest {
				return guestFunc(func(v1.Event) (*v1.Output, error) {
					data := map[string]string{}
					for i := 0; i <= v1.MaxPanelDataEntries; i++ {
						data[string(rune('a'+i))] = "v"
					}
					return &v1.Output{Panels: []v1.UIPanel{{ID: "bad", Data: data}}}, nil
				})
			},
			want: "handle_record",
		},
		{
			name: "log_flood",
			factory: func(h guest.Host) guest.Guest {
				return guestFunc(func(event v1.Event) (*v1.Output, error) {
					if event.Type == v1.EventRequestRecorded && event.Record != nil {
						for i := 0; i <= v1.MaxLogsPerCall; i++ {
							h.Log("flood")
						}
					}
					return &v1.Output{}, nil
				})
			},
			want: "bounds",
		},
		{
			name: "metric_name_flood",
			factory: func(h guest.Host) guest.Guest {
				return guestFunc(func(event v1.Event) (*v1.Output, error) {
					if event.Type == v1.EventRequestRecorded && event.Record != nil {
						h.EmitMetric(event.Record.ID, 1)
					}
					return &v1.Output{}, nil
				})
			},
			want: "bounds",
		},
		{
			name: "error_on_denial",
			factory: func(h guest.Host) guest.Guest {
				return guestFunc(func(event v1.Event) (*v1.Output, error) {
					if event.Type == v1.EventRequestRecorded && event.Record != nil {
						if !h.EmitMetric("needs.grant", 1) {
							return nil, errUnknown
						}
					}
					return &v1.Output{}, nil
				})
			},
			want: "capability_denial",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			failures := Run(tc.factory)
			if len(failures) == 0 {
				t.Fatal("the suite passed a violating guest")
			}
			found := false
			for _, failure := range failures {
				if failure.Case == tc.want {
					found = true
				}
			}
			if !found {
				t.Fatalf("failures = %+v, want case %q", failures, tc.want)
			}
		})
	}
}
