package lifecycle

import "errors"

// Kinds of failure a caller may want to tell apart (errors.Is), such as the
// web API choosing a status code. The error's own message is the one to show.
var (
	// ErrInvalid is a request that can't be carried out as asked.
	ErrInvalid = errors.New("invalid request")
	// ErrExists is a name already in use.
	ErrExists = errors.New("already exists")
	// ErrNotFound is something named in the request that doesn't exist.
	ErrNotFound = errors.New("not found")
	// ErrBusy is a VM or cluster something else is working on.
	ErrBusy = errors.New("busy")
	// ErrNotRunning is returned for operations on a running VM. See also
	// ErrVMRunning.
	ErrNotRunning = errors.New("not running")
)

// kindError marks an error as one of the kinds above without changing its
// message.
type kindError struct {
	error
	kind error
}

func (e kindError) Unwrap() error        { return e.error }
func (e kindError) Is(target error) bool { return target == e.kind }

func invalid(err error) error { return kindError{err, ErrInvalid} }
