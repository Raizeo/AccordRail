package evidence

import (
	"archive/zip"
	"bufio"
	"errors"
	"io"
	"io/fs"
	"strings"
)

// ArchiveLimits bounds the compressed input, the number of central-directory
// entries, their total declared expanded size, and each entry's expansion ratio.
// Every limit must be positive. MaxArchiveBytes bounds metadata allocations in
// archive/zip even when an untrusted directory lies about its entry count.
type ArchiveLimits struct {
	MaxArchiveBytes      int64
	MaxEntries           int
	MaxUncompressedBytes uint64
	MaxRatio             uint64
}

// PDFLimits bounds the bytes inspected. One additional byte may be read to
// distinguish an exact-size document from a truncated inspection.
type PDFLimits struct {
	MaxBytes int64
}

type InspectionStatus string

const (
	InspectionSafe       InspectionStatus = "safe"
	InspectionSuspicious InspectionStatus = "suspicious"
	InspectionRejected   InspectionStatus = "rejected"
)

type InspectionFinding struct {
	Code string
	// Entry is the one-based central-directory position, or zero for a
	// document-level finding. Never include untrusted filenames or contents.
	Entry int
}

type InspectionResult struct {
	Status   InspectionStatus
	Findings []InspectionFinding
}

var (
	ErrInvalidInspectionLimits = errors.New("evidence: invalid inspection limits")
	ErrMalformedArchive        = errors.New("evidence: invalid ZIP archive")
	ErrMalformedPDF            = errors.New("evidence: invalid PDF header")
	ErrInspectionLimit         = errors.New("evidence: inspection byte limit exceeded")
	ErrInspectionRead          = errors.New("evidence: inspection read failed")
)

func (r *InspectionResult) reject(code string, entry int) {
	r.Status = InspectionRejected
	r.Findings = append(r.Findings, InspectionFinding{Code: code, Entry: entry})
}

// InspectZIP checks declared central-directory metadata only. It never opens
// or decompresses entries, and never writes to disk. A safe result means no
// heuristic fired, not that the content is validated or free from malware.
func InspectZIP(r io.ReaderAt, size int64, limits ArchiveLimits) (InspectionResult, error) {
	result := InspectionResult{Status: InspectionSafe}
	if r == nil || limits.MaxArchiveBytes <= 0 || limits.MaxEntries <= 0 ||
		limits.MaxUncompressedBytes == 0 || limits.MaxRatio == 0 {
		result.reject("invalid_limits", 0)
		return result, ErrInvalidInspectionLimits
	}
	if size <= 0 {
		result.reject("malformed_archive", 0)
		return result, ErrMalformedArchive
	}
	if size > limits.MaxArchiveBytes {
		result.reject("archive_size_limit", 0)
		return result, ErrInspectionLimit
	}
	// Limit reads to the declared archive, including for callers whose ReaderAt
	// also contains bytes outside it. Check paths ourselves consistently on
	// every OS and regardless of GODEBUG=zipinsecurepath.
	zr, err := zip.NewReader(io.NewSectionReader(r, 0, size), size)
	if err != nil && !errors.Is(err, zip.ErrInsecurePath) {
		result.reject("malformed_archive", 0)
		return result, ErrMalformedArchive
	}
	if len(zr.File) > limits.MaxEntries {
		result.reject("entry_count_limit", 0)
		return result, nil
	}

	var total uint64
	totalExceeded := false
	for i, file := range zr.File {
		entry := i + 1
		if unsafeArchivePath(file.Name) {
			result.reject("unsafe_path", entry)
		}
		if file.Mode()&fs.ModeSymlink != 0 {
			result.reject("symlink", entry)
		}
		// Bit 0 indicates encryption; bit 6 indicates strong encryption.
		if file.Flags&((1<<0)|(1<<6)) != 0 {
			result.reject("encrypted_entry", entry)
		}
		// Check the bound before addition, so hostile ZIP64 sizes cannot
		// wrap the accumulator.
		if !totalExceeded {
			if file.UncompressedSize64 > limits.MaxUncompressedBytes-total {
				result.reject("total_uncompressed_limit", 0)
				totalExceeded = true
			} else {
				total += file.UncompressedSize64
			}
		}
		if exceedsRatio(file.UncompressedSize64, file.CompressedSize64, limits.MaxRatio) {
			result.reject("compression_ratio_limit", entry)
		}
	}
	if err != nil && result.Status == InspectionSafe {
		// A stricter future stdlib path check must never be ignored.
		result.reject("unsafe_path", 0)
	}
	return result, nil
}

func unsafeArchivePath(name string) bool {
	// Backslashes and colons are rejected on every platform, including
	// Windows drive and UNC paths. Do not normalize away traversal.
	if name == "" || strings.HasPrefix(name, "/") || strings.ContainsAny(name, "\\:\x00") {
		return true
	}
	if strings.HasSuffix(name, "/") {
		name = strings.TrimSuffix(name, "/")
	}
	for _, part := range strings.Split(name, "/") {
		// Windows strips trailing dots/spaces in ordinary path components.
		if part == "" || strings.TrimRight(part, ". ") != part {
			return true
		}
	}
	return false
}

func exceedsRatio(expanded, compressed, maxRatio uint64) bool {
	if compressed == 0 {
		return expanded > 0
	}
	// Equivalent to expanded > compressed*maxRatio, without overflow or
	// floating-point rounding. Equality is permitted.
	q, rem := expanded/compressed, expanded%compressed
	return q > maxRatio || (q == maxRatio && rem != 0)
}

var pdfRiskNames = [...]string{"JS", "JavaScript", "Launch", "EmbeddedFile", "OpenAction", "Encrypt"}

// InspectPDF screens raw PDF names (including #xx escapes) without decoding
// streams, executing actions, or parsing the complete PDF object graph.
// Findings are conservative indicators, not proof of malware; a safe result
// cannot replace a real scanner. The name buffer and finding count are fixed,
// independently of input size.
func InspectPDF(r io.Reader, limits PDFLimits) (InspectionResult, error) {
	result := InspectionResult{Status: InspectionSafe}
	if r == nil || limits.MaxBytes <= 0 {
		result.reject("invalid_limits", 0)
		return result, ErrInvalidInspectionLimits
	}
	limited := &io.LimitedReader{R: r, N: limits.MaxBytes}
	reader := bufio.NewReaderSize(limited, 32*1024)
	// A header is the only structural check; this is deliberately not a PDF parser.
	const header = "%PDF-"
	for i := 0; i < len(header); i++ {
		b, err := reader.ReadByte()
		if err != nil || b != header[i] {
			if err != nil && err != io.EOF {
				result.reject("read_failed", 0)
				return result, ErrInspectionRead
			}
			result.reject("malformed_pdf", 0)
			return result, ErrMalformedPDF
		}
	}

	// The longest risky name is EmbeddedFile, with at most three raw bytes
	// per decoded byte. Longer names cannot match any complete risky name.
	var name [3 * len("EmbeddedFile")]byte
	length := 0
	inName := false
	var seen [len(pdfRiskNames)]bool
	finish := func() {
		if inName && length <= len(name) {
			decoded, valid := decodePDFName(name[:length])
			if valid {
				for i, risk := range pdfRiskNames {
					if decoded == risk {
						seen[i] = true
					}
				}
			}
		}
		length, inName = 0, false
	}
	for {
		b, err := reader.ReadByte()
		if err == io.EOF {
			finish()
			break
		}
		if err != nil {
			result.reject("read_failed", 0)
			return result, ErrInspectionRead
		}
		if pdfNameDelimiter(b) {
			finish()
			inName = b == '/'
			continue
		}
		if inName && length <= len(name) {
			if length < len(name) {
				name[length] = b
			}
			length++
		}
	}
	for i, risk := range pdfRiskNames {
		if seen[i] {
			result.Status = InspectionSuspicious
			result.Findings = append(result.Findings, InspectionFinding{Code: "pdf_" + risk})
		}
	}
	if limited.N == 0 {
		// Probe only one extra byte; unlike MaxBytes+1 this cannot overflow.
		probe := bufio.NewReader(io.LimitReader(r, 1))
		_, err := probe.ReadByte()
		if err == nil {
			result.reject("pdf_size_limit", 0)
			return result, ErrInspectionLimit
		}
		if err != io.EOF {
			result.reject("read_failed", 0)
			return result, ErrInspectionRead
		}
	}
	return result, nil
}

func pdfNameDelimiter(b byte) bool {
	switch b {
	case 0, '\t', '\n', '\f', '\r', ' ', '(', ')', '<', '>', '[', ']', '{', '}', '/', '%':
		return true
	}
	return false
}

func decodePDFName(raw []byte) (string, bool) {
	var decoded [len("EmbeddedFile")]byte
	n := 0
	for i := 0; i < len(raw); i++ {
		if n == len(decoded) {
			return "", false
		}
		b := raw[i]
		if b == '#' {
			if i+2 >= len(raw) {
				return "", false
			}
			hi, ok1 := hexDigit(raw[i+1])
			lo, ok2 := hexDigit(raw[i+2])
			if !ok1 || !ok2 {
				return "", false
			}
			b = hi<<4 | lo
			i += 2
		}
		decoded[n] = b
		n++
	}
	return string(decoded[:n]), true
}

func hexDigit(b byte) (byte, bool) {
	switch {
	case b >= '0' && b <= '9':
		return b - '0', true
	case b >= 'a' && b <= 'f':
		return b - 'a' + 10, true
	case b >= 'A' && b <= 'F':
		return b - 'A' + 10, true
	default:
		return 0, false
	}
}
