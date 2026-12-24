package security

import (
	"bytes"
	"strings"
	"testing"
)

func TestProtectRoundTrip(t *testing.T) {
	p, err := Protect("s3cret-ключ")
	if err != nil || strings.Contains(p, "s3cret") || !IsProtected(p) {
		t.Fatal(p, err)
	}
	if got, err := Unprotect(p); err != nil || got != "s3cret-ключ" {
		t.Fatal(got, err)
	}
	for _, bad := range []string{"", "plain", "dpapi:", "dpapi:!!!", "dpapi:AAAA"} {
		if _, err := Unprotect(bad); err == nil {
			t.Errorf("Unprotect(%q) succeeded", bad)
		}
	}
}

func TestRedact(t *testing.T) {
	var b bytes.Buffer
	w := &RedactingWriter{W: &b, Secrets: func() []string { return []string{"my-management-value", ""} }}
	in := `value=my-management-value Authorization: Bearer abcdefghijkl sk-ant-oat01-AbC_d-9 {"access_token":"tok12345","refresh_token": "r-98765"} \"api_key\":\"zzzz9999\" 5-hour usage 61%` + "\n"
	if n, err := w.Write([]byte(in)); err != nil || n != len(in) {
		t.Fatal(n, err)
	}
	out := b.String()
	for _, s := range []string{"my-management-value", "abcdefghijkl", "AbC_d", "tok12345", "r-98765", "zzzz9999"} {
		if strings.Contains(out, s) {
			t.Errorf("%q leaked: %s", s, out)
		}
	}
	if !strings.Contains(out, "5-hour usage 61%") {
		t.Error("harmless text was damaged")
	}
}
