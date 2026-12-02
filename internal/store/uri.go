package store

import "strings"

// EncodeURI percent-encodes bytes for a signed object-store URL. Only unreserved
// bytes and, in path mode, slashes are preserved.
func EncodeURI(s string, path bool) string {
	const hexDigits = "0123456789ABCDEF"
	var b strings.Builder
	start := 0
	for i := 0; i < len(s); i++ {
		ch := s[i]
		switch {
		case 'A' <= ch && ch <= 'Z', 'a' <= ch && ch <= 'z', '0' <= ch && ch <= '9',
			ch == '-', ch == '_', ch == '.', ch == '~', ch == '/' && path:
			continue
		}
		if start == 0 {
			b.Grow(len(s) + 2)
		}
		b.WriteString(s[start:i])
		b.WriteByte('%')
		b.WriteByte(hexDigits[ch>>4])
		b.WriteByte(hexDigits[ch&15])
		start = i + 1
	}
	if start == 0 {
		return s
	}
	b.WriteString(s[start:])
	return b.String()
}
