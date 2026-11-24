package plugins

// RefusalError marks a plugin request that valid storage and transport cannot
// satisfy: invalid package data, a policy refusal, or an invalid mutation
// target. The admin status owner maps this type to 400. Operational failures,
// including commit, filesystem, storage and unknown errors, are not refusals and
// map to 500 instead.
//
// Unwrap preserves the primary cause so errors.Is and errors.As keep working
// through contextual wrappers. Error returns that cause's message unchanged so
// the existing operator-facing wire text does not gain a classification prefix.
type RefusalError struct {
	Err error
}

func (e *RefusalError) Error() string { return e.Err.Error() }
func (e *RefusalError) Unwrap() error { return e.Err }

// NewRefusal is the one constructor for the domain-refusal class. A nil cause
// stays nil, so optional error paths cannot accidentally manufacture a refusal.
func NewRefusal(err error) error {
	if err == nil {
		return nil
	}
	return &RefusalError{Err: err}
}
