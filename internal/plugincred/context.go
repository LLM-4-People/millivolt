// Package plugincred carries request-scoped provider credentials across the
// proxy/plugin boundary without persisting them in records, logs, descriptors,
// or responses.
package plugincred

import "context"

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
	if ctx == nil || header == "" || value == "" || host == "" {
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
