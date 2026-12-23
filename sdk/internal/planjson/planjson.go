// Package planjson decodes untrusted delivery plans without allowing two JSON
// spellings of the same field or using file contents in error messages.
package planjson

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"unicode/utf8"
)

const maxPlan = 1 << 20

var ErrInvalid = errors.New("invalid plan JSON")

// Decode requires exactly one bounded object with lowercase, distinct keys,
// no null values, and no fields outside the declared schema.
func Decode(r io.Reader, out any) error {
	if r == nil {
		return ErrInvalid
	}
	b, err := io.ReadAll(io.LimitReader(r, maxPlan+1))
	if err != nil || len(b) > maxPlan || !utf8.Valid(b) {
		return ErrInvalid
	}
	b = bytes.TrimSpace(b)
	if len(b) == 0 || b[0] != '{' {
		return ErrInvalid
	}
	d := json.NewDecoder(bytes.NewReader(b))
	d.UseNumber()
	if !value(d, 0) {
		return ErrInvalid
	}
	if _, err := d.Token(); err != io.EOF {
		return ErrInvalid
	}
	d = json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	if err := d.Decode(out); err != nil {
		return ErrInvalid
	}
	return nil
}

func value(d *json.Decoder, depth int) bool {
	if depth > 16 {
		return false
	}
	t, err := d.Token()
	if err != nil || t == nil {
		return false
	}
	delim, ok := t.(json.Delim)
	if !ok {
		return true
	}
	if delim != '{' && delim != '[' {
		return false
	}
	seen := make(map[string]bool)
	for d.More() {
		if delim == '{' {
			k, err := d.Token()
			name, ok := k.(string)
			if err != nil || !ok || name == "" || name != strings.ToLower(name) || seen[name] {
				return false
			}
			seen[name] = true
		}
		if !value(d, depth+1) {
			return false
		}
	}
	_, err = d.Token()
	return err == nil
}
