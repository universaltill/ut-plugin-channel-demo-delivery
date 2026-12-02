// Package app is the demo delivery-platform adapter: it speaks the demo
// platform's REST API through the host's one network path (channel.HTTP) and
// hands records to the host with channel.Submit. It holds no credential, no
// account name, no store id and no state of its own beyond the host's
// cursors: the host fills {account} (the mode's API host) and {store_ref}
// (the store bound to the connection) into every URL (ADR-0215 Decision 6).
package app

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"time"

	"github.com/universaltill/universal-till/sdk/plugin/channel"
)

// storeBase is every API path's prefix. The plugin never names a host or a
// store itself.
const storeBase = "https://{account}/v1/stores/{store_ref}"

var (
	// idRe is what an id must look like to be put in a URL path. No slash,
	// no dot-only segment, no query or fragment character.
	idRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_:-]{0,127}$`)
	// storeRefRe equals manifest.json channel.store_ref (validate.sh).
	storeRefRe = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
	timeRe     = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}Z$`)
)

// now is the clock; a test replaces it.
var now = func() time.Time { return time.Now().UTC() }

// statusError is a non-2xx answer. It carries the status, the platform's
// short error code and platform status, never a body: bodies may hold
// personal data.
type statusError struct {
	Status     int
	Code       string
	State      string
	RetryAfter int
}

func (e *statusError) Error() string { return fmt.Sprintf("platform answered %d %s", e.Status, e.Code) }

// call sends one request and returns status, headers and raw body.
func call(method, path string, headers map[string]string, body any) (channel.HTTPResponse, error) {
	req := channel.HTTPRequest{Method: method, URL: storeBase + path, Headers: headers}
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return channel.HTTPResponse{}, err
		}
		req.Body = b
		if req.Headers == nil {
			req.Headers = map[string]string{}
		}
		req.Headers["Content-Type"] = "application/json"
	}
	r, err := channel.HTTP(req)
	if err != nil {
		return channel.HTTPResponse{}, err
	}
	return *r, nil
}

// knownErrors is the platform's closed set of error codes worth carrying.
var knownErrors = map[string]bool{"bad_transition": true, "window_expired": true, "store_closed": true, "not_found": true,
	"rate_limited": true, "token_expired": true, "unauthorized": true, "invalid": true, "invalid_reason": true,
	"invalid_prep_minutes": true, "unknown_action": true}

// knownStates is the platform's order status vocabulary.
var knownStates = map[string]bool{"placed": true, "accepted": true, "rejected": true, "expired": true, "preparing": true,
	"ready": true, "picked_up": true, "cancelled": true}

func asError(r channel.HTTPResponse) *statusError {
	var e struct {
		Error  string `json:"error"`
		Status string `json:"status"`
	}
	_ = json.Unmarshal(r.Body, &e)
	se := &statusError{Status: r.Status}
	if knownErrors[e.Error] {
		se.Code = e.Error
	}
	if knownStates[e.Status] {
		se.State = e.Status
	}
	for k, v := range r.Headers {
		if http1Canon(k) == "Retry-After" {
			if n, err := strconv.Atoi(v); err == nil && n >= 0 && n <= 3600 {
				se.RetryAfter = n
			}
		}
	}
	return se
}

func http1Canon(k string) string {
	b := []byte(k)
	up := true
	for i, c := range b {
		if up && c >= 'a' && c <= 'z' {
			b[i] = c - 32
		} else if !up && c >= 'A' && c <= 'Z' {
			b[i] = c + 32
		}
		up = c == '-'
	}
	return string(b)
}

// getJSON GETs path and decodes a 200 answer into v.
func getJSON(path string, v any) error {
	r, err := call("GET", path, nil, nil)
	if err != nil {
		return err
	}
	if r.Status != 200 {
		return asError(r)
	}
	if err := json.Unmarshal(r.Body, v); err != nil {
		return errors.New("platform answered something that is not the documented JSON")
	}
	return nil
}

func okID(id string) bool { return idRe.MatchString(id) }

func esc(id string) string { return url.PathEscape(id) }

// logErr logs an error by a fixed code; the error text is ours (never a
// platform body).
func logErr(code string, err error) {
	channel.Log(channel.LevelWarn, code, map[string]any{"error": err.Error()})
}

func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	cut := n
	for cut > 0 && s[cut]&0xC0 == 0x80 {
		cut--
	}
	return s[:cut]
}
