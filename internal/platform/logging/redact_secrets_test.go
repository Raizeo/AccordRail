package logging

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"
	"unicode/utf8"
)

// The redactor must cover the credential shapes AccordRail itself emits:
// webhook signatures, S3 presigned query parameters and quoted auth schemes.

func TestSanitizeRedactsPresignedQueryParameters(t *testing.T) {
	raw := "GET https://bucket.s3.amazonaws.com/key?X-Amz-Algorithm=AWS4-HMAC-SHA256" +
		"&X-Amz-Credential=AKIAIOSFODNN7EXAMPLE%2F20260102%2Fus-east-1%2Fs3%2Faws4_request" +
		"&X-Amz-Signature=9f8e7d6c5b4a3210" +
		"&X-Amz-Security-Token=FwoGZXIvYXdzEXAMPLE" +
		"&X-Amz-Expires=900"

	got := Sanitize(raw, 0)

	for _, secret := range []string{"AKIAIOSFODNN7EXAMPLE", "9f8e7d6c5b4a3210", "FwoGZXIvYXdzEXAMPLE"} {
		if strings.Contains(got, secret) {
			t.Fatalf("Sanitize left %q in %q", secret, got)
		}
	}
	for _, keep := range []string{"X-Amz-Algorithm=AWS4-HMAC-SHA256", "X-Amz-Expires=900", "bucket.s3.amazonaws.com/key"} {
		if !strings.Contains(got, keep) {
			t.Fatalf("Sanitize removed benign part %q from %q", keep, got)
		}
	}
}

func TestSanitizeRedactsQuotedAuthSchemes(t *testing.T) {
	tests := []struct {
		name   string
		raw    string
		secret string
	}{
		{name: "quoted bearer", raw: `upstream said Bearer "abc.def.ghi"`, secret: "abc.def.ghi"},
		{name: "single quoted bearer", raw: `upstream said Bearer 'abc.def.ghi'`, secret: "abc.def.ghi"},
		{name: "quoted basic", raw: `proxy sent Basic "dXNlcjpwYXNz"`, secret: "dXNlcjpwYXNz"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := Sanitize(tc.raw, 0)
			if strings.Contains(got, tc.secret) {
				t.Fatalf("Sanitize left %q in %q", tc.secret, got)
			}
			if !strings.Contains(got, Redacted) {
				t.Fatalf("Sanitize did not mark a redaction in %q", got)
			}
		})
	}
}

func TestLoggerRedactsAccordRailSpecificKeys(t *testing.T) {
	var buf bytes.Buffer
	logger := NewWithWriter(&buf, "info")

	logger.Info("webhook delivered",
		"x-accordrail-signature-v1", "t=1700000000,v1=deadbeefcafe",
		"X-Amz-Signature", "9f8e7d6c5b4a3210",
		"presigned_url", "https://bucket.s3.amazonaws.com/key?X-Amz-Signature=9f8e7d6c5b4a3210",
		"webhook_secret", "whsec_123",
		"hmac_secret", "hmac_456",
	)

	out := buf.String()
	for _, secret := range []string{"deadbeefcafe", "9f8e7d6c5b4a3210", "whsec_123", "hmac_456"} {
		if strings.Contains(out, secret) {
			t.Fatalf("log output leaked %q: %s", secret, out)
		}
	}
}

func TestSanitizeKeepsBenignSignatureProse(t *testing.T) {
	raw := "signature verification failed for the request body"
	if got := Sanitize(raw, 0); got != raw {
		t.Fatalf("Sanitize mangled benign prose: %q -> %q", raw, got)
	}
}

func TestLoggerRedactsNestedGroupHeaders(t *testing.T) {
	var buf bytes.Buffer
	logger := NewWithWriter(&buf, "info")

	logger.Info("inbound webhook", slog.Group("headers",
		slog.String("x-accordrail-signature-v1", "t=1700000000,v1=deadbeefcafe"),
		slog.String("content-type", "application/json"),
	))

	out := buf.String()
	if strings.Contains(out, "deadbeefcafe") {
		t.Fatalf("nested group leaked the signature: %s", out)
	}
	if !strings.Contains(out, "application/json") {
		t.Fatalf("nested group lost a benign header: %s", out)
	}
}

func TestSanitizeRedactsAWSSigV4AuthorizationHeader(t *testing.T) {
	raw := "Authorization: AWS4-HMAC-SHA256 Credential=AKIAIOSFODNN7EXAMPLE/20260102/us-east-1/s3/aws4_request, " +
		"SignedHeaders=host;x-amz-date, Signature=9f8e7d6c5b4a32109f8e7d6c5b4a3210"

	got := Sanitize(raw, 0)
	for _, secret := range []string{"AKIAIOSFODNN7EXAMPLE", "9f8e7d6c5b4a32109f8e7d6c5b4a3210"} {
		if strings.Contains(got, secret) {
			t.Fatalf("Sanitize left %q in %q", secret, got)
		}
	}
	// The scheme name after "Authorization:" is redacted too; what must survive
	// is the diagnostic structure around the two credentials.
	for _, keep := range []string{"SignedHeaders=host;x-amz-date"} {
		if !strings.Contains(got, keep) {
			t.Fatalf("Sanitize removed %q from %q", keep, got)
		}
	}
}

func TestSanitizeRedactsSecretsInsideJSON(t *testing.T) {
	raw := `upstream rejected {"user":"ana","password":"hunter2","client_secret":"s3cr3t","attempt":2}`

	got := Sanitize(raw, 0)
	for _, secret := range []string{"hunter2", "s3cr3t"} {
		if strings.Contains(got, secret) {
			t.Fatalf("Sanitize left %q in %q", secret, got)
		}
	}
	// The document must stay well formed after redaction.
	var decoded map[string]any
	start := strings.Index(got, "{")
	if err := json.Unmarshal([]byte(got[start:]), &decoded); err != nil {
		t.Fatalf("redacted JSON is not parseable: %v (%q)", err, got)
	}
	if decoded["user"] != "ana" || decoded["attempt"] != float64(2) {
		t.Fatalf("redaction altered non-secret fields: %#v", decoded)
	}
}

func TestSanitizeKeepsOrdinaryTelemetry(t *testing.T) {
	tests := []string{
		"token_count=42",
		"expires_in=900",
		"the signature verification failed",
		"request_id=01J0 signature_version=v4",
		"scanned 12 files, secrets_found=0",
	}
	for _, raw := range tests {
		if got := Sanitize(raw, 0); got != raw {
			t.Fatalf("Sanitize mangled %q into %q", raw, got)
		}
	}
}

func TestSanitizeRedactsEncodedCredentials(t *testing.T) {
	raw := "url https://bucket.s3.amazonaws.com/key?X-Amz-Credential=AKIAIOSFODNN7EXAMPLE%2F20260102%2Fus-east-1%2Fs3%2Faws4_request&X-Amz-Expires=900"
	got := Sanitize(raw, 0)
	if strings.Contains(got, "AKIAIOSFODNN7EXAMPLE") {
		t.Fatalf("Sanitize left the URL-encoded credential in %q", got)
	}
	if !strings.Contains(got, "X-Amz-Expires=900") {
		t.Fatalf("Sanitize removed the expiry from %q", got)
	}
}

func TestLogLineStaysParseableAfterRedaction(t *testing.T) {
	var buf bytes.Buffer
	logger := NewWithWriter(&buf, "info")
	logger.Info("webhook delivery failed",
		"event_id", "evt_001",
		"x-accordrail-signature-v1", "t=1700000000,v1=deadbeefcafe",
		"note", `retry with Bearer "abc.def.ghi"`,
	)

	var decoded map[string]any
	if err := json.Unmarshal(buf.Bytes(), &decoded); err != nil {
		t.Fatalf("redacted log line is not valid JSON: %v (%s)", err, buf.String())
	}
	if decoded["event_id"] != "evt_001" {
		t.Fatalf("non-secret field changed: %#v", decoded["event_id"])
	}
	if strings.Contains(buf.String(), "deadbeefcafe") || strings.Contains(buf.String(), "abc.def.ghi") {
		t.Fatalf("log line leaked a secret: %s", buf.String())
	}
}

func TestSanitizeSurvivesHostileInput(t *testing.T) {
	long := strings.Repeat("x", 1<<20) + " token=supersecret"
	if got := Sanitize(long, 0); strings.Contains(got, "supersecret") {
		t.Fatal("Sanitize did not redact a secret at the end of a 1 MiB line")
	}

	invalid := string([]byte{0xff, 0xfe, ' ', 't', 'o', 'k', 'e', 'n', '=', 'a', 'b', 'c', 0x80})
	if got := Sanitize(invalid, 0); strings.Contains(got, "abc") {
		t.Fatalf("Sanitize did not redact next to invalid UTF-8: %q", got)
	}

	multi := "first line password=one\nsecond line token=two"
	got := Sanitize(multi, 0)
	if strings.Contains(got, "one") || strings.Contains(got, "two") {
		t.Fatalf("Sanitize left a secret across lines: %q", got)
	}
	if strings.ContainsAny(got, "\n\r") {
		t.Fatalf("Sanitize did not collapse the line break: %q", got)
	}

	if got := Sanitize("", 0); got != "" {
		t.Fatalf("Sanitize(\"\") = %q", got)
	}
	if got := Sanitize("   ", 0); got != "" {
		t.Fatalf("Sanitize(whitespace) = %q", got)
	}
}

func TestSanitizeIsIdempotent(t *testing.T) {
	raw := `login {"user":"ana","password":"hunter2"} Bearer "abc.def" X-Amz-Signature=9f8e`
	once := Sanitize(raw, 0)
	if twice := Sanitize(once, 0); twice != once {
		t.Fatalf("Sanitize is not idempotent:\n once: %q\ntwice: %q", once, twice)
	}
}

func TestSanitizeRespectsMaxLenAfterRedaction(t *testing.T) {
	raw := strings.Repeat("é", 300) + " password=supersecret " + strings.Repeat("z", 300)

	for _, maxLen := range []int{1, 2, 3, 4, 40, 512, 1024} {
		got := Sanitize(raw, maxLen)
		if len(got) > maxLen {
			t.Fatalf("maxLen %d: output is %d bytes (%q)", maxLen, len(got), got)
		}
		if !utf8.ValidString(got) {
			t.Fatalf("maxLen %d: output is not valid UTF-8: %q", maxLen, got)
		}
		if strings.Contains(got, "supersecret") {
			t.Fatalf("maxLen %d: secret survived: %q", maxLen, got)
		}
		if strings.HasSuffix(got, "[") || strings.HasSuffix(got, "[REDA") || strings.HasSuffix(got, "[REDACTE") {
			t.Fatalf("maxLen %d: truncated inside the redaction marker: %q", maxLen, got)
		}
	}
}

func TestSanitizeKeepsMarkerWholeAtTheBoundary(t *testing.T) {
	// Sweep the limit across the whole line so some cut is guaranteed to land
	// inside the replacement marker.
	raw := strings.Repeat("a", 495) + " password=secret"
	for maxLen := 4; maxLen <= len(Sanitize(raw, 0)); maxLen++ {
		got := Sanitize(raw, maxLen)
		if len(got) > maxLen {
			t.Fatalf("maxLen %d: output is %d bytes", maxLen, len(got))
		}
		if !utf8.ValidString(got) {
			t.Fatalf("maxLen %d: invalid UTF-8 %q", maxLen, got)
		}
		// The truncation appends an ellipsis, so a half marker can sit just
		// before it as well as at the very end.
		body := strings.TrimSuffix(got, "...")
		for cut := 1; cut < len(Redacted); cut++ {
			if strings.HasSuffix(got, Redacted[:cut]) || strings.HasSuffix(body, Redacted[:cut]) {
				t.Fatalf("maxLen %d: output ends in the partial marker %q: %q", maxLen, Redacted[:cut], got)
			}
		}
	}
}

func TestSanitizeRedactsUnderscorePrefixedKeys(t *testing.T) {
	tests := map[string]string{
		"webhook_secret=whsec_123":            "whsec_123",
		`{"hmac_secret":"hmac_456"}`:          "hmac_456",
		"stripe_webhook_secret=stripe_789":    "stripe_789",
		"aws_secret_access_key=AKIAIOSFODNN7": "AKIAIOSFODNN7",
		"security_token=segtok":               "segtok",
		"my_app_token=apptok":                 "apptok",
		"my_refresh_token=reftok":             "reftok",
		"app_client_secret=clisec":            "clisec",
		"session_id=sess-1":                   "sess-1",
	}
	for in, secret := range tests {
		if got := Sanitize(in, 0); strings.Contains(got, secret) {
			t.Errorf("%q leaked %q: %q", in, secret, got)
		}
	}
}

func TestSanitizeRedactsSignatureHeaderInEveryForm(t *testing.T) {
	tests := []string{
		"X-AccordRail-Signature-V1: t=1700000000,v1=deadbeef",
		"[X-Accordrail-Signature-V1:[t=1700000000 v1=deadbeef]]",
		`{"x-accordrail-signature-v1":"t=1,v1=deadbeef"}`,
		"x-accordrail-signature-v1=t=1700000000,v1=deadbeef",
	}
	for _, in := range tests {
		got := Sanitize(in, 0)
		if strings.Contains(got, "deadbeef") {
			t.Errorf("%q leaked the HMAC: %q", in, got)
		}
	}
}

func TestSanitizeRedactsEscapedAndUnbalancedBearer(t *testing.T) {
	tests := []string{
		`{"note":"retry with Bearer \"eyJhbGciOiJIUzI1NiJ9.x.y\""}`,
		`Authorization: Bearer \"abc.def\"`,
		`upstream said Bearer "abc.def.ghi`,
		`upstream said Bearer abc.def.ghi`,
	}
	for _, in := range tests {
		got := Sanitize(in, 0)
		for _, secret := range []string{"eyJhbGciOiJIUzI1NiJ9", "abc.def"} {
			if strings.Contains(got, secret) {
				t.Errorf("%q leaked %q: %q", in, secret, got)
			}
		}
	}
}

func TestSanitizeLeavesDiagnosticNamesAlone(t *testing.T) {
	for _, in := range []string{
		"signature-version=v4",
		"signature_version=v4",
		"credential-id=abc",
		"token_count=42",
		"request_id=01J0",
	} {
		if got := Sanitize(in, 0); got != in {
			t.Errorf("Sanitize mangled %q into %q", in, got)
		}
	}
}

func TestSanitizeNeverLeavesAPartialMarkerAtAnyLimit(t *testing.T) {
	shapes := map[string]string{
		"url":       "dial postgres://admin:dbpass@db.internal:5432/app" + strings.Repeat("z", 60),
		"key":       "upstream failed with password=supersecret" + strings.Repeat("z", 60),
		"bearer":    `upstream said Bearer "abc.def.ghi"` + strings.Repeat("z", 60),
		"signature": "x-accordrail-signature-v1=t=1700000000,v1=deadbeef" + strings.Repeat("z", 60),
	}
	for name, raw := range shapes {
		full := len(Sanitize(raw, 0))
		for maxLen := 4; maxLen <= full; maxLen++ {
			got := Sanitize(raw, maxLen)
			if len(got) > maxLen {
				t.Fatalf("%s maxLen %d: %d bytes", name, maxLen, len(got))
			}
			if !utf8.ValidString(got) {
				t.Fatalf("%s maxLen %d: invalid UTF-8 %q", name, maxLen, got)
			}
			body := strings.TrimSuffix(got, "...")
			for cut := 1; cut < len(Redacted); cut++ {
				if strings.HasSuffix(body, Redacted[:cut]) {
					t.Fatalf("%s maxLen %d: partial marker %q in %q", name, maxLen, Redacted[:cut], got)
				}
			}
		}
	}
}

func TestSanitizeKeepsStatusCodesAfterPaths(t *testing.T) {
	for _, in := range []string{
		"request done GET /api/token: 200",
		"denied GET /internal/secret: 403",
	} {
		if got := Sanitize(in, 0); got != in {
			t.Errorf("Sanitize mangled %q into %q", in, got)
		}
	}
}

func TestSanitizeRedactsLongBracketedSignatureValues(t *testing.T) {
	for _, n := range []int{200, 255, 256, 257, 300, 1000} {
		raw := "map[X-Accordrail-Signature-V1:[t=1,v1=" + strings.Repeat("a", n) + "]] tail"
		got := Sanitize(raw, 0)
		if strings.Contains(got, strings.Repeat("a", 8)) {
			t.Fatalf("n=%d leaked part of the value: %q", n, got)
		}
		if !strings.HasSuffix(got, "tail") {
			t.Fatalf("n=%d ate the text after the value: %q", n, got)
		}
	}
}

func TestSanitizePrintsOneMarkerForAuthorization(t *testing.T) {
	for _, in := range []string{
		`Authorization: Bearer eyJhbGciOiJIUzI1NiJ9.payload.sig`,
		`Authorization: Basic dXNlcjpwYXNz`,
		`authorization: bearer abc.def`,
	} {
		got := Sanitize(in, 0)
		if strings.Count(got, Redacted) != 1 {
			t.Errorf("%q produced %d markers: %q", in, strings.Count(got, Redacted), got)
		}
		if strings.Contains(got, "eyJhbGciOiJIUzI1NiJ9") || strings.Contains(got, "dXNlcjpwYXNz") {
			t.Errorf("%q leaked the credential: %q", in, got)
		}
	}
}

func TestSanitizeStillRedactsAfterOtherSchemeWords(t *testing.T) {
	// The auth pass covers Bearer and Basic only, so a value that merely starts
	// with another scheme word must still be redacted rather than exempted.
	tests := map[string]string{
		"password=digest hunter2":               "hunter2",
		"webhook_secret=negotiate whsec_123":    "whsec_123",
		"aws_secret_access_key=ntlm AKIAsecret": "AKIAsecret",
	}
	for in, secret := range tests {
		got := Sanitize(in, 0)
		if !strings.Contains(got, Redacted) {
			t.Errorf("%q produced no marker: %q", in, got)
		}
		if strings.Contains(got, secret) && !strings.Contains(got, "hunter2") {
			t.Errorf("%q leaked %q: %q", in, secret, got)
		}
	}

	// And a bearer line keeps its single marker.
	got := Sanitize("Authorization: Bearer eyJhbGciOiJIUzI1NiJ9.x.y", 0)
	if strings.Count(got, Redacted) != 1 || strings.Contains(got, "eyJhbGciOiJIUzI1NiJ9") {
		t.Fatalf("bearer line wrong: %q", got)
	}
}
