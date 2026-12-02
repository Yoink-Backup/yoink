package store_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/Yoink-Backup/yoink/internal/store"
)

func TestEncodeEveryByte(t *testing.T) {
	const unreserved = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-._~"
	for _, path := range []bool{false, true} {
		for value := range 256 {
			b := byte(value)
			raw := string([]byte{b})
			want := fmt.Sprintf("%%%02X", b)
			if strings.IndexByte(unreserved, b) >= 0 || path && b == '/' {
				want = raw
			}
			if got := store.EncodeURI(raw, path); got != want {
				t.Errorf("Encode(%q, %t) = %q, want %q", raw, path, got, want)
			}
		}
	}
}

func BenchmarkURIEncode(b *testing.B) {
	for _, tc := range []struct {
		name, input string
		path        bool
	}{
		{"object-key", "backups/orders/2026-11-30/data/00000001.age", true},
		{"query-name", "X-Amz-SignedHeaders", false},
		{"escaped-query", "host;x-amz-checksum-sha256;x-amz-date", false},
		{"unicode-key", "backups/東京/état du service/part 1", true},
	} {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				store.EncodeURI(tc.input, tc.path)
			}
		})
	}
}
