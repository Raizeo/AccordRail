package evidence

import (
	"archive/zip"
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"io/fs"
	"math"
	"reflect"
	"strings"
	"testing"
)

func archiveFixture(t *testing.T, names ...string) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := zip.NewWriter(&buf)
	for _, name := range names {
		h := &zip.FileHeader{Name: name, Method: zip.Store}
		if name == "link" {
			h.SetMode(fs.ModeSymlink | 0777)
		}
		f, err := w.CreateHeader(h)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasSuffix(name, "/") {
			if _, err := io.WriteString(f, "fixture"); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func inspectArchiveFixture(t *testing.T, data []byte, limits ArchiveLimits) InspectionResult {
	t.Helper()
	result, err := InspectZIP(bytes.NewReader(data), int64(len(data)), limits)
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func containsFinding(result InspectionResult, code string) bool {
	for _, finding := range result.Findings {
		if finding.Code == code {
			return true
		}
	}
	return false
}

func TestInspectZIPCleanAndLimits(t *testing.T) {
	data := archiveFixture(t, "dir/", "dir/report.txt", "other.txt")
	limits := ArchiveLimits{MaxArchiveBytes: int64(len(data)), MaxEntries: 3, MaxUncompressedBytes: 14, MaxRatio: 1}
	got := inspectArchiveFixture(t, data, limits)
	if got.Status != InspectionSafe || len(got.Findings) != 0 {
		t.Fatalf("clean archive: %+v", got)
	}
	for _, tc := range []struct {
		name   string
		change func(*ArchiveLimits)
		code   string
	}{
		{"count", func(l *ArchiveLimits) { l.MaxEntries = 2 }, "entry_count_limit"},
		{"total", func(l *ArchiveLimits) { l.MaxUncompressedBytes = 13 }, "total_uncompressed_limit"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := limits
			tc.change(&l)
			got := inspectArchiveFixture(t, data, l)
			if got.Status != InspectionRejected || !containsFinding(got, tc.code) {
				t.Fatalf("got %+v, want %s", got, tc.code)
			}
		})
	}
	limits.MaxArchiveBytes--
	got, err := InspectZIP(bytes.NewReader(data), int64(len(data)), limits)
	if !errors.Is(err, ErrInspectionLimit) || got.Status != InspectionRejected {
		t.Fatalf("archive byte limit: %+v, %v", got, err)
	}
}

func TestInspectZIPPathsAndSymlink(t *testing.T) {
	limits := ArchiveLimits{1 << 20, 10, 1 << 20, 100}
	for _, name := range []string{"../../evil", "inside/../evil", "/absolute", "C:/drive", "C:relative", "a\\..\\escape", "\\\\server\\share", "inside//empty", "inside/.. /evil", "dir./name"} {
		t.Run(name, func(t *testing.T) {
			got := inspectArchiveFixture(t, archiveFixture(t, name), limits)
			if got.Status != InspectionRejected || !containsFinding(got, "unsafe_path") {
				t.Fatalf("unsafe path: %+v", got)
			}
		})
	}
	got := inspectArchiveFixture(t, archiveFixture(t, "link"), limits)
	if got.Status != InspectionRejected || !containsFinding(got, "symlink") {
		t.Fatalf("symlink: %+v", got)
	}
	// The result is independent of the stdlib's optional insecure-path setting.
	t.Setenv("GODEBUG", "zipinsecurepath=0")
	got = inspectArchiveFixture(t, archiveFixture(t, "../escape"), limits)
	if got.Status != InspectionRejected || !containsFinding(got, "unsafe_path") {
		t.Fatalf("strict stdlib path mode: %+v", got)
	}
}

func TestInspectZIPEncryptedAndRatioMetadata(t *testing.T) {
	limits := ArchiveLimits{1 << 20, 10, 1 << 20, 10}
	for _, flags := range []uint16{1, 1 << 6} {
		data := archiveFixture(t, "sample")
		// Simulate encrypted central-directory metadata, not an actual
		// encrypted file. InspectZIP never opens the entry.
		offset := bytes.Index(data, []byte("PK\x01\x02"))
		if offset < 0 {
			t.Fatal("missing central directory")
		}
		binary.LittleEndian.PutUint16(data[offset+8:], flags)
		got := inspectArchiveFixture(t, data, limits)
		if got.Status != InspectionRejected || !containsFinding(got, "encrypted_entry") {
			t.Fatalf("encrypted metadata: %+v", got)
		}
	}
	// Exercise ratio checks with metadata only, no large allocation or
	// decompression required.
	data := archiveFixture(t, "sample")
	offset := bytes.Index(data, []byte("PK\x01\x02"))
	binary.LittleEndian.PutUint32(data[offset+20:], 10)
	binary.LittleEndian.PutUint32(data[offset+24:], 101)
	got := inspectArchiveFixture(t, data, limits)
	if got.Status != InspectionRejected || !containsFinding(got, "compression_ratio_limit") {
		t.Fatalf("ratio: %+v", got)
	}
	for _, tc := range []struct {
		expanded, compressed, ratio uint64
		want                        bool
	}{
		{0, 0, 1, false}, {1, 0, 1, true}, {100, 10, 10, false},
		{101, 10, 10, true}, {math.MaxUint64, math.MaxUint64, math.MaxUint64, false},
		{math.MaxUint64, 1, math.MaxUint64 - 1, true},
	} {
		if got := exceedsRatio(tc.expanded, tc.compressed, tc.ratio); got != tc.want {
			t.Fatalf("ratio %+v: %t", tc, got)
		}
	}
}

type noArchiveRead struct{ t *testing.T }

func (r noArchiveRead) ReadAt([]byte, int64) (int, error) {
	r.t.Fatal("oversized archive must not be read")
	return 0, io.EOF
}

func TestInspectZIPInvalidInput(t *testing.T) {
	limits := ArchiveLimits{64, 4, 64, 10}
	r, err := InspectZIP(noArchiveRead{t}, 65, limits)
	if !errors.Is(err, ErrInspectionLimit) || r.Status != InspectionRejected {
		t.Fatalf("oversized: %+v %v", r, err)
	}
	r, err = InspectZIP(bytes.NewReader([]byte("not a zip")), 9, limits)
	if !errors.Is(err, ErrMalformedArchive) || r.Status != InspectionRejected {
		t.Fatalf("malformed: %+v %v", r, err)
	}
	r, err = InspectZIP(bytes.NewReader(nil), 0, ArchiveLimits{})
	if !errors.Is(err, ErrInvalidInspectionLimits) || r.Status != InspectionRejected {
		t.Fatalf("invalid limits: %+v %v", r, err)
	}
}

func TestInspectPDFTokens(t *testing.T) {
	for _, token := range pdfRiskNames {
		t.Run(token, func(t *testing.T) {
			doc := "%PDF-1.7\n<<" + "/" + token + " /" + token + ">>\n%%EOF"
			got, err := InspectPDF(strings.NewReader(doc), PDFLimits{int64(len(doc))})
			want := InspectionResult{Status: InspectionSuspicious, Findings: []InspectionFinding{{Code: "pdf_" + token}}}
			if err != nil || !reflect.DeepEqual(got, want) {
				t.Fatalf("got %+v, %v; want %+v", got, err, want)
			}
		})
	}
	for _, tc := range []struct{ doc, code string }{
		{"%PDF-1.7\n/Java#53cript", "pdf_JavaScript"},
		{"%PDF-1.7\n/#4a#53", "pdf_JS"},
		{"%PDF-1.7\n/Embedded#46ile", "pdf_EmbeddedFile"},
	} {
		got, err := InspectPDF(strings.NewReader(tc.doc), PDFLimits{1024})
		if err != nil || got.Status != InspectionSuspicious || !containsFinding(got, tc.code) {
			t.Fatalf("escaped name: %+v %v", got, err)
		}
	}
	doc := "%PDF-1.7\n<< /JSuffix /JavaScriptLong /OpenActionable /J#00S >>\n%%EOF"
	got, err := InspectPDF(strings.NewReader(doc), PDFLimits{int64(len(doc))})
	if err != nil || got.Status != InspectionSafe || len(got.Findings) != 0 {
		t.Fatalf("clean PDF: %+v %v", got, err)
	}
}

type byteReader struct{ r io.Reader }

func (r byteReader) Read(p []byte) (int, error) {
	if len(p) > 1 {
		p = p[:1]
	}
	return r.r.Read(p)
}

func TestInspectPDFBoundaryAndBoundedRead(t *testing.T) {
	doc := "%PDF-" + strings.Repeat(" ", 32*1024-8) + "/JavaScript\n"
	for _, reader := range []io.Reader{strings.NewReader(doc), byteReader{strings.NewReader(doc)}} {
		got, err := InspectPDF(reader, PDFLimits{int64(len(doc))})
		if err != nil || got.Status != InspectionSuspicious || !containsFinding(got, "pdf_JavaScript") {
			t.Fatalf("split name: %+v %v", got, err)
		}
	}
	// The cap stops inspection without buffering or consuming the remainder.
	s := strings.NewReader("%PDF-1.7\n/JS\n" + strings.Repeat("x", 100_000))
	size := s.Len()
	const limit = 30
	got, err := InspectPDF(s, PDFLimits{limit})
	if !errors.Is(err, ErrInspectionLimit) || got.Status != InspectionRejected ||
		!containsFinding(got, "pdf_size_limit") || !containsFinding(got, "pdf_JS") {
		t.Fatalf("truncation: %+v %v", got, err)
	}
	if read := size - s.Len(); read != limit+1 {
		t.Fatalf("read %d bytes, want %d", read, limit+1)
	}
}

type failedPDFReader struct{}

func (failedPDFReader) Read([]byte) (int, error) { return 0, errors.New("private reader detail") }

func TestInspectPDFFailsClosed(t *testing.T) {
	for _, tc := range []struct {
		name   string
		reader io.Reader
		limits PDFLimits
		want   error
	}{
		{"invalid", strings.NewReader("not PDF"), PDFLimits{20}, ErrMalformedPDF},
		{"empty", strings.NewReader(""), PDFLimits{20}, ErrMalformedPDF},
		{"bad limits", strings.NewReader("%PDF-1.7"), PDFLimits{}, ErrInvalidInspectionLimits},
		{"read error", io.MultiReader(strings.NewReader("%PDF-1.7"), failedPDFReader{}), PDFLimits{20}, ErrInspectionRead},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := InspectPDF(tc.reader, tc.limits)
			if !errors.Is(err, tc.want) || got.Status != InspectionRejected || len(got.Findings) == 0 {
				t.Fatalf("got %+v, %v; want %v", got, err, tc.want)
			}
		})
	}
}
