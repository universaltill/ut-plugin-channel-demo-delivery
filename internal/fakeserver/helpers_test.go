//go:build !wasip1

package fakeserver

import (
	"bytes"
	"encoding/json"
	"testing"
)

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func bytesContains(b []byte, s string) bool { return bytes.Contains(b, []byte(s)) }
