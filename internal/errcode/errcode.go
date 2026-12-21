// Package errcode gives errors a machine-readable code: a short, stable
// snake_case name for what went wrong, which usage telemetry reports in place
// of the message. Messages can quote user input; codes never do.
package errcode

import (
	"errors"
	"fmt"
)

// Coded is an error with a code. An empty code means it has none.
type Coded interface {
	error
	Code() string
}

// Error is an error with a code, for sentinels: each New or Errorf returns a
// distinct pointer, so errors.Is compares sentinels as it does errors.New's.
type Error struct {
	code string
	err  error
}

// New returns an error with code and message msg.
func New(code, msg string) error {
	return &Error{code: code, err: errors.New(msg)}
}

// Errorf returns an error with code and a message formatted like fmt.Errorf's.
// It wraps what a %w verb names, so errors.Is sees through it.
func Errorf(code, format string, a ...any) error {
	return &Error{code: code, err: fmt.Errorf(format, a...)}
}

func (e *Error) Error() string { return e.err.Error() }

// Code is the error's code.
func (e *Error) Code() string { return e.code }

// Unwrap exposes what the message wrapped with %w, if anything.
func (e *Error) Unwrap() []error {
	switch u := e.err.(type) {
	case interface{ Unwrap() error }:
		return []error{u.Unwrap()}
	case interface{ Unwrap() []error }:
		return u.Unwrap()
	}
	return nil
}

// Of returns the first non-empty code in err's tree, searched in the order
// errors.Is searches it, or "" when there is none.
func Of(err error) string {
	if err == nil {
		return ""
	}
	if c, ok := err.(Coded); ok && c.Code() != "" {
		return c.Code()
	}
	switch u := err.(type) {
	case interface{ Unwrap() error }:
		return Of(u.Unwrap())
	case interface{ Unwrap() []error }:
		for _, inner := range u.Unwrap() {
			if code := Of(inner); code != "" {
				return code
			}
		}
	}
	return ""
}
