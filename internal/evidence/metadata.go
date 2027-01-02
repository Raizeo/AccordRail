package evidence

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"mime"
	"net/url"
	"strings"
	"time"
)

const (
	// MaxIdentifierLength bounds organization, transaction, obligation, evidence, submitter, and source identifiers.
	MaxIdentifierLength = 256
	// MaxObjectKeyLength bounds opaque object-storage keys.
	MaxObjectKeyLength = 512
	// MaxMediaTypeLength bounds normalized MIME media type strings.
	MaxMediaTypeLength = 256
)

var (
	// ErrInvalidMetadata indicates evidence metadata failed identifier or structural validation.
	ErrInvalidMetadata = errors.New("evidence: invalid metadata")
	// ErrInvalidStatus indicates an unsupported evidence verification status.
	ErrInvalidStatus = errors.New("evidence: invalid verification status")
	// ErrInvalidSize indicates a negative evidence byte size.
	ErrInvalidSize = errors.New("evidence: size_bytes cannot be negative")
	// ErrInvalidObjectKey indicates an empty, unsafe, or non-opaque object key (such as a URL or credential-bearing string).
	ErrInvalidObjectKey = errors.New("evidence: invalid object key")
)

// VerificationStatus represents the verification lifecycle state of an evidence record.
type VerificationStatus string

const (
	StatusPending    VerificationStatus = "pending"
	StatusVerified   VerificationStatus = "verified"
	StatusRejected   VerificationStatus = "rejected"
	StatusSuperseded VerificationStatus = "superseded"
)

// IsValid reports whether s is a recognized VerificationStatus.
func (s VerificationStatus) IsValid() bool {
	switch s {
	case StatusPending, StatusVerified, StatusRejected, StatusSuperseded:
		return true
	default:
		return false
	}
}

// ParseVerificationStatus validates and returns a typed VerificationStatus.
func ParseVerificationStatus(raw string) (VerificationStatus, error) {
	status := VerificationStatus(strings.TrimSpace(raw))
	if !status.IsValid() {
		return "", fmt.Errorf("%w: %q", ErrInvalidStatus, raw)
	}
	return status, nil
}

// Metadata captures tenant-scoped, domain-facing evidence provenance and
// verification state without storing binary file contents or storage credentials.
type Metadata struct {
	ID             string
	OrganizationID string
	TransactionID  string
	ObligationID   *string
	ObjectKey      string
	ChecksumSHA256 string
	SizeBytes      int64
	MediaType      string
	SubmitterID    string
	Source         string
	Status         VerificationStatus
	CreatedAt      time.Time
	UpdatedAt      time.Time
}

// NewMetadata constructs and validates a Metadata record, normalizing ChecksumSHA256
// and MediaType and defensively copying ObligationID.
func NewMetadata(
	id string,
	organizationID string,
	transactionID string,
	obligationID *string,
	objectKey string,
	checksumSHA256 string,
	sizeBytes int64,
	mediaType string,
	submitterID string,
	source string,
	status VerificationStatus,
) (Metadata, error) {
	var clonedObligation *string
	if obligationID != nil {
		val := *obligationID
		clonedObligation = &val
	}

	meta := Metadata{
		ID:             id,
		OrganizationID: organizationID,
		TransactionID:  transactionID,
		ObligationID:   clonedObligation,
		ObjectKey:      objectKey,
		ChecksumSHA256: strings.ToLower(strings.TrimSpace(checksumSHA256)),
		SizeBytes:      sizeBytes,
		MediaType:      normalizeMediaType(mediaType),
		SubmitterID:    submitterID,
		Source:         source,
		Status:         status,
	}
	if err := meta.Validate(); err != nil {
		return Metadata{}, err
	}
	return meta, nil
}

// Validate checks all required resource references, opaque object-key invariants,
// checksum format, non-negative size, media type, and verification status.
func (m Metadata) Validate() error {
	if err := validateIdentifier("id", m.ID); err != nil {
		return err
	}
	if err := validateIdentifier("organization_id", m.OrganizationID); err != nil {
		return err
	}
	if err := validateIdentifier("transaction_id", m.TransactionID); err != nil {
		return err
	}
	if m.ObligationID != nil {
		if err := validateIdentifier("obligation_id", *m.ObligationID); err != nil {
			return err
		}
	}
	if err := validateObjectKey(m.ObjectKey); err != nil {
		return err
	}
	if err := validateChecksumSHA256(m.ChecksumSHA256); err != nil {
		return err
	}
	if m.SizeBytes < 0 {
		return fmt.Errorf("%w: %w", ErrInvalidMetadata, ErrInvalidSize)
	}
	if err := validateMediaType(m.MediaType); err != nil {
		return err
	}
	if err := validateIdentifier("submitter_id", m.SubmitterID); err != nil {
		return err
	}
	if err := validateIdentifier("source", m.Source); err != nil {
		return err
	}
	if !m.Status.IsValid() {
		return fmt.Errorf("%w: %w: %q", ErrInvalidMetadata, ErrInvalidStatus, m.Status)
	}
	return nil
}

// GenerateObjectKey derives a deterministic, opaque object-storage key scoped by
// organization, transaction, and evidence ID without embedding bucket names,
// storage credentials, public URLs, or untrusted client filenames.
//
// Object-storage adapters combine this key with the configured private bucket
// at upload/download time and issue short-lived pre-signed access only after
// application-level authorization succeeds.
func GenerateObjectKey(organizationID, transactionID, evidenceID string) (string, error) {
	if err := validateIdentifier("organization_id", organizationID); err != nil {
		return "", err
	}
	if err := validateIdentifier("transaction_id", transactionID); err != nil {
		return "", err
	}
	if err := validateIdentifier("evidence_id", evidenceID); err != nil {
		return "", err
	}

	key := fmt.Sprintf(
		"orgs/%s/transactions/%s/evidence/%s",
		url.PathEscape(organizationID),
		url.PathEscape(transactionID),
		url.PathEscape(evidenceID),
	)
	if err := validateObjectKey(key); err != nil {
		return "", err
	}
	return key, nil
}

func validateIdentifier(name, value string) error {
	if strings.TrimSpace(value) == "" {
		return fmt.Errorf("%w: %s is required", ErrInvalidMetadata, name)
	}
	if len(value) > MaxIdentifierLength {
		return fmt.Errorf("%w: %s exceeds maximum length of %d bytes", ErrInvalidMetadata, name, MaxIdentifierLength)
	}
	return nil
}

func validateObjectKey(key string) error {
	if strings.TrimSpace(key) == "" {
		return fmt.Errorf("%w: %w: object_key is required", ErrInvalidMetadata, ErrInvalidObjectKey)
	}
	if len(key) > MaxObjectKeyLength {
		return fmt.Errorf("%w: %w: object_key exceeds maximum length of %d bytes", ErrInvalidMetadata, ErrInvalidObjectKey, MaxObjectKeyLength)
	}
	if strings.HasPrefix(key, "/") || strings.Contains(key, "\\") || strings.Contains(key, "://") || strings.ContainsAny(key, "?#") {
		return fmt.Errorf("%w: %w: object_key must be an opaque key, not a URL or absolute path", ErrInvalidMetadata, ErrInvalidObjectKey)
	}
	for _, seg := range strings.Split(key, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return fmt.Errorf("%w: %w: object_key contains invalid path segment", ErrInvalidMetadata, ErrInvalidObjectKey)
		}
	}
	return nil
}

func validateChecksumSHA256(checksum string) error {
	if len(checksum) != sha256.Size*2 {
		return fmt.Errorf("%w: %w", ErrInvalidMetadata, ErrInvalidChecksum)
	}
	for i := 0; i < len(checksum); i++ {
		c := checksum[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return fmt.Errorf("%w: %w", ErrInvalidMetadata, ErrInvalidChecksum)
		}
	}
	if _, err := hex.DecodeString(checksum); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidMetadata, ErrInvalidChecksum)
	}
	return nil
}

func normalizeMediaType(raw string) string {
	mediaType, _, err := mime.ParseMediaType(raw)
	if err != nil {
		return strings.TrimSpace(raw)
	}
	return strings.ToLower(mediaType)
}

func validateMediaType(raw string) error {
	if strings.TrimSpace(raw) == "" || len(raw) > MaxMediaTypeLength {
		return fmt.Errorf("%w: %w", ErrInvalidMetadata, ErrUnsupportedMediaType)
	}
	mediaType, _, err := mime.ParseMediaType(raw)
	if err != nil || mediaType == "" || strings.Contains(mediaType, "*") {
		return fmt.Errorf("%w: %w", ErrInvalidMetadata, ErrUnsupportedMediaType)
	}
	return nil
}
