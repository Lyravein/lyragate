package accounts

import (
	"fmt"
	"io"
)

// Format closes fmt's non-string-verb fallback, which otherwise reflects private
// fields (for example %d can include a raw string in its formatting diagnostic).
// Deliberately ignore flags, width and verb: no formatting route exposes data.
func (a Account) Format(s fmt.State, _ rune)    { _, _ = io.WriteString(s, a.String()) }
func (s Snapshot) Format(out fmt.State, _ rune) { _, _ = io.WriteString(out, s.String()) }
func (r Registry) Format(s fmt.State, _ rune)   { _, _ = io.WriteString(s, r.String()) }
func (t Tokens) Format(s fmt.State, _ rune)     { _, _ = io.WriteString(s, t.String()) }
func (i Input) Format(s fmt.State, _ rune)      { _, _ = io.WriteString(s, i.String()) }
func (e Evidence) Format(s fmt.State, _ rune)   { _, _ = io.WriteString(s, e.String()) }
