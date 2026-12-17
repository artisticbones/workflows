package loop

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func FuzzNormalize(f *testing.F) {
	seeds := []string{
		"",
		"   \r\n\t  ",
		"2026-12-17T22:30:01.123456Z FAIL TestX (0.01s) at 0xc0001a2b00",
		"2026/01/02 03:04:05 panic: runtime error 0xDEADBEEF took 1h2m3.45s",
		"elapsed 42µs 100us 500ns 12.3ms",
		"\xff\xfe\x00invalid utf8 0x1234 99:99:99 (0.00s)",
	}
	for _, s := range seeds {
		f.Add(s)
	}

	f.Fuzz(func(t *testing.T, input string) {
		norm := NormalizeErrorLog(input)
		normAgain := NormalizeErrorLog(norm)
		require.Equal(t, norm, normAgain, "NormalizeErrorLog must be idempotent")

		fp := ErrorFingerprint(input)
		require.Len(t, fp, 16, "ErrorFingerprint must always be 8 bytes (16 hex chars)")
		for i := 0; i < len(fp); i++ {
			c := fp[i]
			isHex := (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')
			require.True(t, isHex, "unexpected non-hex char %q in fingerprint %q", c, fp)
		}
	})
}
