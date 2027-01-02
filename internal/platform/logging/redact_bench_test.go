package logging

import (
	"strconv"
	"strings"
	"testing"
)

const benchShort = "connect postgres://admin:dbpass@db.internal:5432/app"

const benchRealistic = `webhook delivery failed event_id=evt_001 organization_id=org_42 ` +
	`url=https://api.example.com/hooks/accordrail?X-Amz-Signature=9f8e7d6c5b4a3210&X-Amz-Expires=900 ` +
	`Authorization: AWS4-HMAC-SHA256 Credential=AKIAIOSFODNN7EXAMPLE/20260102/us-east-1/s3/aws4_request, ` +
	`SignedHeaders=host;x-amz-date, Signature=9f8e7d6c5b4a32109f8e7d6c5b4a3210 ` +
	`retry with Bearer "abc.def.ghi" after 250ms, attempt 2 of 5, last error: context deadline exceeded`

func BenchmarkSanitizeShort(b *testing.B) {
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		_ = Sanitize(benchShort, 0)
	}
}

func BenchmarkSanitizeRealistic(b *testing.B) {
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		_ = Sanitize(benchRealistic, 0)
	}
}

// adversarialPayload builds the kind of input that would make a backtracking
// engine stall: long runs of separators, key prefixes, quotes and signature
// markers with no match at the end.
func adversarialPayload(kind string, n int) string {
	switch kind {
	case "equals":
		return strings.Repeat("a=", n)
	case "signature":
		return strings.Repeat("signature", n)
	case "quotes":
		return strings.Repeat(`"password":`, n)
	case "nearmiss":
		return strings.Repeat("token_count=1 ", n)
	case "url":
		return strings.Repeat("http://a:b@", n)
	case "scheme":
		return strings.Repeat("bearer ", n)
	case "bracket":
		return strings.Repeat("x-accordrail-signature-v1=[a ", n)
	case "brace":
		return strings.Repeat("x-accordrail-signature-v1={a ", n)
	}
	return ""
}

func BenchmarkSanitizeAdversarial(b *testing.B) {
	for _, kind := range []string{
		"equals", "signature", "quotes", "nearmiss", "url", "scheme", "bracket", "brace",
	} {
		for _, size := range []int{1 << 10, 1 << 14, 1 << 18} {
			payload := adversarialPayload(kind, size)
			b.Run(kind+"/"+strconv.Itoa(size), func(b *testing.B) {
				b.SetBytes(int64(len(payload)))
				for i := 0; i < b.N; i++ {
					_ = Sanitize(payload, 0)
				}
			})
		}
	}
}
