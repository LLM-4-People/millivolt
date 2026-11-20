// Package plugincred carries request-scoped provider credentials across the
// proxy/plugin boundary without persisting them in records, logs, descriptors,
// or responses.
package plugincred

import "context"

// MaxValueBytes bounds the credential value the carrier retains. Plugin
// delivery queues a bounded number of events, and every event keeps one
// request credential until the dispatcher drains it; without a value cap, one
// client header could retain up to the server's header ceiling per event.
// Eight KiB is the fetch boundary's credential cap as well, so the carrier
// and the fetch refusal cannot drift. The fetch header budget is smaller, so
// a value above that budget could never be used anyway.
const MaxValueBytes = 8 << 10

type requestCredentialKey struct{}

// Credential is the provider auth header and value used by a tracked inference
// request, bound to the provider host the request was sent to. The value
// already includes any configured auth prefix. Host is the exact host[:port]
// of the request's own provider target: the fetch boundary attaches a request
// credential only to that destination, never to another allowlisted host.
type Credential struct {
	Header string
	Value  string
	Host   string
}

// With attaches a request-scoped credential to a context for the duration of
// a plugin call. All three fields are required: a credential without its
// provider host could never pass the fetch boundary's host binding, so it is
// not attached at all.
func With(ctx context.Context, header, value, host string) context.Context {
	if ctx == nil || header == "" || value == "" || host == "" || len(value) > MaxValueBytes {
		return ctx
	}
	return context.WithValue(ctx, requestCredentialKey{}, &Credential{Header: header, Value: value, Host: host})
}

// From returns the request-scoped credential carried by ctx, if any.
func From(ctx context.Context) *Credential {
	if ctx == nil {
		return nil
	}
	cred, _ := ctx.Value(requestCredentialKey{}).(*Credential)
	return cred
}
