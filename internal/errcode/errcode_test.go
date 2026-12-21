package errcode

import (
	"errors"
	"fmt"
	"testing"
)

// uncoded has a Code method that reports no code, like an API error whose
// response carried none.
type uncoded struct{ err error }

func (e *uncoded) Error() string { return "uncoded" }
func (e *uncoded) Code() string  { return "" }
func (e *uncoded) Unwrap() error { return e.err }

func TestOf(t *testing.T) {
	// Given
	inner := New("inner", "inner failed")
	outer := Errorf("outer", "outer failed: %w", inner)
	tests := []struct {
		name string
		err  error
		want string
	}{
		{"nil", nil, ""},
		{"uncoded", errors.New("boom"), ""},
		{"coded", inner, "inner"},
		{"wrapped", fmt.Errorf("doing it: %w", inner), "inner"},
		{"outermost wins", outer, "outer"},
		{"empty code is skipped", &uncoded{err: inner}, "inner"},
		{"joined, in order", errors.Join(errors.New("boom"), inner, outer), "inner"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			// When / Then
			if got := Of(tc.err); got != tc.want {
				t.Errorf("Of() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestSentinelsCompareByIdentity(t *testing.T) {
	// Given
	a, b := New("same", "same"), New("same", "same")

	// When
	outer := Errorf("outer", "outer: %w", a)

	// Then
	if errors.Is(a, b) {
		t.Error("distinct sentinels must not match")
	}
	if !errors.Is(outer, a) || outer.Error() != "outer: same" {
		t.Errorf("Errorf must wrap %%w and keep the message; got %q", outer.Error())
	}
}
