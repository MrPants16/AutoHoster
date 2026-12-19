package config

import (
	"fmt"
	"log/slog"
)

// redactedText replaces a secret wherever it would be printed or logged.
const redactedText string = "[redacted]"

// Secret holds a password or key. Printing, logging or encoding it never
// shows the value; call Reveal where the value is really needed.
type Secret struct {
	value []byte
}

// NewSecret wraps a value. An empty value means "not set".
func NewSecret(value []byte) Secret {
	return Secret{value: value}
}

// IsSet reports whether the secret has a value.
func (s Secret) IsSet() bool {
	return len(s.value) > 0
}

// Reveal returns the value. Don't keep the slice longer than needed and
// never log it.
func (s Secret) Reveal() []byte {
	return s.value
}

// String hides the value.
func (s Secret) String() string {
	return s.describe()
}

// Format hides the value for every fmt verb, including %#v, %x and %d.
func (s Secret) Format(state fmt.State, _ rune) {
	_, _ = state.Write([]byte(s.describe()))
}

// LogValue hides the value in slog output.
func (s Secret) LogValue() slog.Value {
	return slog.StringValue(s.describe())
}

// MarshalText hides the value in JSON, YAML and similar encoders.
func (s Secret) MarshalText() ([]byte, error) {
	return []byte(s.describe()), nil
}

func (s Secret) describe() string {
	if !s.IsSet() {
		return "[not set]"
	}
	return redactedText
}
