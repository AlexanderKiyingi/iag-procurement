package repo

import "errors"

// refusal is an error whose text is the whole message for the user, with a kind
// (ErrConflict, ErrInvalidArgument, …) the handlers map to a status. Wrapping
// the kind with %w puts its name in front of the message.
type refusal struct {
	kind error
	msg  string
}

func (r *refusal) Error() string        { return r.msg }
func (r *refusal) Is(target error) bool { return errors.Is(r.kind, target) }

func refuse(kind error, msg string) error { return &refusal{kind: kind, msg: msg} }
