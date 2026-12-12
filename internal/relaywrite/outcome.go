// Package relaywrite distinguishes failure before a socket write from an
// uncertain write result. Only the socket owner can make that distinction.
package relaywrite

import "errors"

type notAttempted struct {
	cause error
}

func (e *notAttempted) Error() string { return e.cause.Error() }
func (e *notAttempted) Unwrap() error { return e.cause }

// BeforeWrite marks failure before entering the socket's Write or WriteTo.
// Never infer this from a timeout, cancellation, or the reported byte count
// after invoking the writer. A partial delivery may already have occurred.
func BeforeWrite(err error) error {
	if err == nil {
		return nil
	}
	return &notAttempted{cause: err}
}

// IsNotAttempted accepts only explicit evidence from the socket owner.
func IsNotAttempted(err error) bool {
	// A joined error can also contain an uncertain write. Only follow
	// single-cause wrappers of the marked pre-write failure.
	for err != nil {
		if _, ok := err.(*notAttempted); ok {
			return true
		}
		err = errors.Unwrap(err)
	}
	return false
}
