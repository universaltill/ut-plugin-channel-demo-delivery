package fakeplatform

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
)

// Form is how a webhook signature covers the request (ADR-0215 Decision 5,
// webhooks.verify.canonical of the manifest).
type Form int

const (
	// FormPrefixed signs the sequence header's value, one space, then the raw
	// body (canonical `{sequence_header} + " " + body`, the Deliveroo-style
	// form). This is what manifest.json declares.
	FormPrefixed Form = iota
	// FormPlain signs the raw body only (canonical `body`).
	FormPlain
)

func (f Form) String() string {
	if f == FormPlain {
		return "plain"
	}
	return "prefixed"
}

// Header names of a webhook delivery (manifest channel.webhooks.verify).
const (
	SignatureHeader = "X-Demo-Signature"
	SequenceHeader  = "X-Demo-Sequence"
)

// Sign is the hex HMAC-SHA256 of the signed form of body.
func Sign(form Form, secret []byte, sequence string, body []byte) string {
	mac := hmac.New(sha256.New, secret)
	if form == FormPrefixed {
		mac.Write([]byte(sequence + " "))
	}
	mac.Write(body)
	return hex.EncodeToString(mac.Sum(nil))
}

// Verify checks a delivery's signature the way the cloud host does: exactly
// one signature header (and, in the prefixed form, exactly one non-empty
// sequence header without spaces), compared in constant time.
func Verify(form Form, secret []byte, h http.Header, body []byte) bool {
	sigs := h.Values(SignatureHeader)
	if len(sigs) != 1 || len(secret) == 0 {
		return false
	}
	got, err := hex.DecodeString(sigs[0])
	if err != nil || len(got) != sha256.Size {
		return false
	}
	seq := ""
	if form == FormPrefixed {
		seqs := h.Values(SequenceHeader)
		if len(seqs) != 1 || seqs[0] == "" || len(seqs[0]) > 128 {
			return false
		}
		for i := 0; i < len(seqs[0]); i++ {
			if c := seqs[0][i]; c <= ' ' || c >= 0x7f {
				return false
			}
		}
		seq = seqs[0]
	}
	want, _ := hex.DecodeString(Sign(form, secret, seq, body))
	return hmac.Equal(got, want)
}
