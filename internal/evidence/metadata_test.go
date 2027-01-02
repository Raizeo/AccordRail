package evidence

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"testing"
)

func validChecksum() string {
	sum := sha256.Sum256([]byte("sample-evidence-bytes"))
	return hex.EncodeToString(sum[:])
}

func TestVerificationStatus(t *testing.T) {
	valid := []VerificationStatus{StatusPending, StatusVerified, StatusRejected, StatusSuperseded}
	for _, st := range valid {
		if !st.IsValid() {
			t.Fatalf("%q.IsValid() = false, want true", st)
		}
		parsed, err := ParseVerificationStatus(string(st))
		if err != nil || parsed != st {
			t.Fatalf("ParseVerificationStatus(%q) = (%q, %v), want (%q, nil)", st, parsed, err, st)
		}
	}

	if _, err := ParseVerificationStatus("approved"); !errors.Is(err, ErrInvalidStatus) {
		t.Fatalf("ParseVerificationStatus(approved) error = %v, want ErrInvalidStatus", err)
	}
}

func TestGenerateObjectKey(t *testing.T) {
	key, err := GenerateObjectKey("org-1", "tx-42", "ev-9")
	if err != nil {
		t.Fatalf("GenerateObjectKey() error = %v", err)
	}
	want := "orgs/org-1/transactions/tx-42/evidence/ev-9"
	if key != want {
		t.Fatalf("GenerateObjectKey() = %q, want %q", key, want)
	}
	if strings.Contains(key, "://") || strings.Contains(key, "?") {
		t.Fatalf("object key %q must not contain URL schemes or query params", key)
	}

	if _, err := GenerateObjectKey("", "tx-42", "ev-9"); !errors.Is(err, ErrInvalidMetadata) {
		t.Fatalf("GenerateObjectKey(blank org) error = %v, want ErrInvalidMetadata", err)
	}
}

func TestNewMetadataValidAndDefensiveCopy(t *testing.T) {
	ob := "ob-1"
	upperChecksum := strings.ToUpper(validChecksum())

	meta, err := NewMetadata(
		"ev-1",
		"org-1",
		"tx-1",
		&ob,
		"orgs/org-1/transactions/tx-1/evidence/ev-1",
		upperChecksum,
		1024,
		"Application/PDF; charset=binary",
		"user-1",
		"api_upload",
		StatusPending,
	)
	if err != nil {
		t.Fatalf("NewMetadata() error = %v", err)
	}

	if meta.ChecksumSHA256 != validChecksum() {
		t.Fatalf("ChecksumSHA256 = %q, want lowercase %q", meta.ChecksumSHA256, validChecksum())
	}
	if meta.MediaType != "application/pdf" {
		t.Fatalf("MediaType = %q, want application/pdf", meta.MediaType)
	}

	// Mutating caller pointer must not affect Metadata.ObligationID.
	ob = "mutated"
	if meta.ObligationID == nil || *meta.ObligationID != "ob-1" {
		t.Fatalf("ObligationID = %v, want ob-1", meta.ObligationID)
	}
}

func TestMetadataValidationRejectsInvalidInputs(t *testing.T) {
	blank := "   "
	validKey := "orgs/org-1/transactions/tx-1/evidence/ev-1"
	sum := validChecksum()

	cases := []struct {
		name    string
		meta    Metadata
		wantErr error
	}{
		{
			name: "blank id",
			meta: Metadata{
				ID: "", OrganizationID: "org-1", TransactionID: "tx-1",
				ObjectKey: validKey, ChecksumSHA256: sum, SizeBytes: 10,
				MediaType: "application/pdf", SubmitterID: "u-1", Source: "api", Status: StatusPending,
			},
			wantErr: ErrInvalidMetadata,
		},
		{
			name: "blank organization_id",
			meta: Metadata{
				ID: "ev-1", OrganizationID: " ", TransactionID: "tx-1",
				ObjectKey: validKey, ChecksumSHA256: sum, SizeBytes: 10,
				MediaType: "application/pdf", SubmitterID: "u-1", Source: "api", Status: StatusPending,
			},
			wantErr: ErrInvalidMetadata,
		},
		{
			name: "blank transaction_id",
			meta: Metadata{
				ID: "ev-1", OrganizationID: "org-1", TransactionID: "",
				ObjectKey: validKey, ChecksumSHA256: sum, SizeBytes: 10,
				MediaType: "application/pdf", SubmitterID: "u-1", Source: "api", Status: StatusPending,
			},
			wantErr: ErrInvalidMetadata,
		},
		{
			name: "blank optional obligation_id",
			meta: Metadata{
				ID: "ev-1", OrganizationID: "org-1", TransactionID: "tx-1", ObligationID: &blank,
				ObjectKey: validKey, ChecksumSHA256: sum, SizeBytes: 10,
				MediaType: "application/pdf", SubmitterID: "u-1", Source: "api", Status: StatusPending,
			},
			wantErr: ErrInvalidMetadata,
		},
		{
			name: "url as object_key",
			meta: Metadata{
				ID: "ev-1", OrganizationID: "org-1", TransactionID: "tx-1",
				ObjectKey: "https://bucket.s3.amazonaws.com/key?X-Amz-Credential=abc", ChecksumSHA256: sum, SizeBytes: 10,
				MediaType: "application/pdf", SubmitterID: "u-1", Source: "api", Status: StatusPending,
			},
			wantErr: ErrInvalidObjectKey,
		},
		{
			name: "path traversal in object_key",
			meta: Metadata{
				ID: "ev-1", OrganizationID: "org-1", TransactionID: "tx-1",
				ObjectKey: "orgs/../secret", ChecksumSHA256: sum, SizeBytes: 10,
				MediaType: "application/pdf", SubmitterID: "u-1", Source: "api", Status: StatusPending,
			},
			wantErr: ErrInvalidObjectKey,
		},
		{
			name: "negative size",
			meta: Metadata{
				ID: "ev-1", OrganizationID: "org-1", TransactionID: "tx-1",
				ObjectKey: validKey, ChecksumSHA256: sum, SizeBytes: -1,
				MediaType: "application/pdf", SubmitterID: "u-1", Source: "api", Status: StatusPending,
			},
			wantErr: ErrInvalidSize,
		},
		{
			name: "invalid checksum",
			meta: Metadata{
				ID: "ev-1", OrganizationID: "org-1", TransactionID: "tx-1",
				ObjectKey: validKey, ChecksumSHA256: "not-hex", SizeBytes: 10,
				MediaType: "application/pdf", SubmitterID: "u-1", Source: "api", Status: StatusPending,
			},
			wantErr: ErrInvalidChecksum,
		},
		{
			name: "wildcard media type",
			meta: Metadata{
				ID: "ev-1", OrganizationID: "org-1", TransactionID: "tx-1",
				ObjectKey: validKey, ChecksumSHA256: sum, SizeBytes: 10,
				MediaType: "image/*", SubmitterID: "u-1", Source: "api", Status: StatusPending,
			},
			wantErr: ErrUnsupportedMediaType,
		},
		{
			name: "invalid status",
			meta: Metadata{
				ID: "ev-1", OrganizationID: "org-1", TransactionID: "tx-1",
				ObjectKey: validKey, ChecksumSHA256: sum, SizeBytes: 10,
				MediaType: "application/pdf", SubmitterID: "u-1", Source: "api", Status: VerificationStatus("unknown"),
			},
			wantErr: ErrInvalidStatus,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.meta.Validate()
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("Validate() error = %v, want %v", err, tc.wantErr)
			}
		})
	}
}
