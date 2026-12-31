//go:build linux || darwin

package kruda

import (
	"bytes"
	"errors"
	"strings"
	"testing"
)

func TestWingJSONHeaderRetry(t *testing.T) {
	wantErr := errors.New("encode failed")
	enc := func(buf *bytes.Buffer, v any) error {
		if v == nil {
			buf.WriteString("partial")
			return wantErr
		}
		buf.WriteString(v.(string))
		return nil
	}
	c := newCtx(New(Wing(), WithJSONStreamEncoder(enc)))
	r := acquireResponse()
	defer releaseResponse(r)
	c.resetWing(r, &wingRequest{method: "GET"})
	defer c.cleanup()
	h := c.ResponseWriter().Header()
	h.Set("Retry-After", "5")
	if err := c.JSON(nil); err != wantErr {
		t.Fatalf("first encode: %v", err)
	}
	body := `"` + strings.Repeat("x", 65537) + `"`
	if err := c.JSON(body); err != nil {
		t.Fatal(err)
	}
	h.Set("Retry-After", "6")
	if _, err := r.Write([]byte("\n")); err != nil {
		t.Fatal(err)
	}
	head, got, ok := bytes.Cut(r.buildZeroCopy(), []byte("\r\n\r\n"))
	if !ok || !bytes.Contains(head, []byte("Retry-After: 6")) || string(got) != body+"\n" {
		t.Fatalf("headers %q, body length %d", head, len(got))
	}
}

func TestWingJSONHeaderPreservesWriterStream(t *testing.T) {
	c := newCtx(New(Wing()))
	r := acquireResponse()
	defer releaseResponse(r)
	c.resetWing(r, &wingRequest{method: "GET"})
	defer c.cleanup()
	r.Header().Set("X-Test", "yes")
	if err := r.SetJSONStream(200, func(b *bytes.Buffer, _ any) error {
		_, err := b.WriteString("first")
		return err
	}, nil); err != nil {
		t.Fatal(err)
	}
	if err := c.JSON(42); err != nil {
		t.Fatal(err)
	}
	_, body, _ := bytes.Cut(r.buildZeroCopy(), []byte("\r\n\r\n"))
	if string(body) != "first42" {
		t.Fatalf("body %q, want first42", body)
	}
}
