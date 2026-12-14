// Package dnsname validates and normalizes DNS hostnames (RFC 1123).
//
// Every hostname that reaches the hosts file, mkcert or the TLS loader goes
// through Validate first: a value with spaces, newlines or slashes could
// otherwise inject lines into /etc/hosts or bypass the suffix allowlist.
package dnsname

import (
	"fmt"
	"strings"
)

// Normalize lowercases a hostname and drops one trailing dot.
func Normalize(h string) string {
	return strings.TrimSuffix(strings.ToLower(h), ".")
}

// Validate reports whether h is a valid RFC 1123 hostname: labels of 1 to 63
// ASCII letters, digits or hyphens, not starting or ending with a hyphen,
// separated by single dots, 253 characters at most. Upper case letters are
// accepted; callers normalize first.
func Validate(h string) error {
	if h == "" {
		return fmt.Errorf("empty hostname")
	}
	if len(h) > 253 {
		return fmt.Errorf("hostname %q is longer than 253 characters", h)
	}
	for _, label := range strings.Split(h, ".") {
		if err := validLabel(label); err != nil {
			return fmt.Errorf("invalid hostname %q: %w", h, err)
		}
	}
	return nil
}

func validLabel(l string) error {
	if l == "" {
		return fmt.Errorf("empty label")
	}
	if len(l) > 63 {
		return fmt.Errorf("label %q is longer than 63 characters", l)
	}
	if l[0] == '-' || l[len(l)-1] == '-' {
		return fmt.Errorf("label %q starts or ends with a hyphen", l)
	}
	for i := 0; i < len(l); i++ {
		c := l[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '-':
		default:
			return fmt.Errorf("label %q has character %q (only letters, digits and hyphens)", l, c)
		}
	}
	return nil
}
