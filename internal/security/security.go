// Package security protects secrets at rest (Windows DPAPI) and in log output.
package security

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"io"
	"regexp"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

const protectedPrefix = "dpapi:"

// Extra entropy ties the blob to this application, not only to the user.
var entropy = []byte("cpa-quota-manager/management-key/v1")

// IsProtected reports whether s is a value produced by Protect.
func IsProtected(s string) bool { return strings.HasPrefix(s, protectedPrefix) }

func blob(b []byte) *windows.DataBlob {
	if len(b) == 0 {
		return &windows.DataBlob{}
	}
	return &windows.DataBlob{Size: uint32(len(b)), Data: &b[0]}
}

func takeBlob(b *windows.DataBlob) []byte {
	out := append([]byte{}, unsafe.Slice(b.Data, b.Size)...)
	_, _ = windows.LocalFree(windows.Handle(unsafe.Pointer(b.Data)))
	return out
}

// Protect encrypts s for the current Windows user.
func Protect(s string) (string, error) {
	var out windows.DataBlob
	if err := windows.CryptProtectData(blob([]byte(s)), nil, blob(entropy), 0, nil, windows.CRYPTPROTECT_UI_FORBIDDEN, &out); err != nil {
		return "", err
	}
	return protectedPrefix + base64.StdEncoding.EncodeToString(takeBlob(&out)), nil
}

// Unprotect reverses Protect. It fails for a different Windows user or machine.
func Unprotect(s string) (string, error) {
	if !IsProtected(s) {
		return "", errors.New("value is not DPAPI-protected")
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(s, protectedPrefix))
	if err != nil || len(raw) == 0 {
		return "", errors.New("protected value is corrupt")
	}
	var out windows.DataBlob
	if err := windows.CryptUnprotectData(blob(raw), nil, blob(entropy), 0, nil, windows.CRYPTPROTECT_UI_FORBIDDEN, &out); err != nil {
		return "", err
	}
	return string(takeBlob(&out)), nil
}

// NewToken returns 256 random bits as hex.
func NewToken() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b) // crypto/rand.Read never returns an error
	return hex.EncodeToString(b)
}

var secretPatterns = []*regexp.Regexp{
	regexp.MustCompile(`sk-ant-[A-Za-z0-9_\-]+`),
	regexp.MustCompile(`(?i)(bearer\s+)[A-Za-z0-9._~+/=\-]{8,}`),
	regexp.MustCompile(`(?i)((?:access_token|refresh_token|id_token|api[_-]?key|management[_-]?key|secret[_-]?key|password)\\?["']?\s*[:=]\s*\\?["']?)[^\s"'\\,}&]{4,}`),
	regexp.MustCompile(`eyJ[A-Za-z0-9_\-]{10,}\.[A-Za-z0-9_\-]{10,}\.[A-Za-z0-9_\-]*`),
}

// Redact removes token-shaped strings and the given literal secrets.
func Redact(s string, literals ...string) string {
	for _, l := range literals {
		if len(l) >= 4 {
			s = strings.ReplaceAll(s, l, "[REDACTED]")
		}
	}
	for _, re := range secretPatterns {
		repl := "[REDACTED]"
		if re.NumSubexp() > 0 {
			repl = "${1}[REDACTED]"
		}
		s = re.ReplaceAllString(s, repl)
	}
	return s
}

// RedactingWriter redacts every write. Callers must write whole lines.
type RedactingWriter struct {
	W       io.Writer
	Secrets func() []string
}

func (r *RedactingWriter) Write(p []byte) (int, error) {
	var lits []string
	if r.Secrets != nil {
		lits = r.Secrets()
	}
	if _, err := io.WriteString(r.W, Redact(string(p), lits...)); err != nil {
		return 0, err
	}
	return len(p), nil
}
