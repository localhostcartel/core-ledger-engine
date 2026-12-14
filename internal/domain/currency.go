package domain

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"strings"
)

// Currency represents a 3-letter uppercase ISO-4217 currency code (e.g., USD, EUR, INR).
type Currency string

// ParseCurrency validates and normalizes a 3-letter ASCII uppercase ISO-4217 currency code.
func ParseCurrency(raw string) (Currency, error) {
	code := strings.ToUpper(strings.TrimSpace(raw))
	if len(code) != 3 {
		return "", fmt.Errorf("%w: %q", ErrInvalidCurrency, raw)
	}
	for i := 0; i < 3; i++ {
		if code[i] < 'A' || code[i] > 'Z' {
			return "", fmt.Errorf("%w: %q", ErrInvalidCurrency, raw)
		}
	}
	return Currency(code), nil
}

// String returns the ISO-4217 currency string.
func (c Currency) String() string {
	return string(c)
}

// IsValid reports whether the Currency is a valid 3-letter uppercase code.
func (c Currency) IsValid() bool {
	if len(c) != 3 {
		return false
	}
	for i := 0; i < 3; i++ {
		if c[i] < 'A' || c[i] > 'Z' {
			return false
		}
	}
	return true
}

// NewUUID generates a random RFC 4122 version 4 UUID string in canonical lowercase form.
func NewUUID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("generate uuid: %w", err)
	}
	b[6] = (b[6] & 0x0f) | 0x40 // Version 4
	b[8] = (b[8] & 0x3f) | 0x80 // Variant RFC 4122
	return formatUUID(b), nil
}

// ValidateUUID checks whether s is a canonical 36-character hyphenated UUID.
func ValidateUUID(s string) error {
	if len(s) != 36 {
		return fmt.Errorf("%w: %q", ErrInvalidUUID, s)
	}
	for i := 0; i < 36; i++ {
		switch i {
		case 8, 13, 18, 23:
			if s[i] != '-' {
				return fmt.Errorf("%w: %q", ErrInvalidUUID, s)
			}
		default:
			c := s[i]
			isHex := (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
			if !isHex {
				return fmt.Errorf("%w: %q", ErrInvalidUUID, s)
			}
		}
	}
	return nil
}

func formatUUID(b [16]byte) string {
	var buf [36]byte
	hex.Encode(buf[0:8], b[0:4])
	buf[8] = '-'
	hex.Encode(buf[9:13], b[4:6])
	buf[13] = '-'
	hex.Encode(buf[14:18], b[6:8])
	buf[18] = '-'
	hex.Encode(buf[19:23], b[8:10])
	buf[23] = '-'
	hex.Encode(buf[24:36], b[10:16])
	return string(buf[:])
}
