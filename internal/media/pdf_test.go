package media

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestReadPDFMetadata(t *testing.T) {
	var document strings.Builder
	document.WriteString("%PDF-1.4\n")
	offsets := []int{0}
	objects := []string{
		"<< /Type /Catalog /Pages 2 0 R >>",
		"<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
		"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] >>",
		"<< /Title (EchoGallery Book) /Author (Test Author) /Subject (PDF metadata) >>",
	}
	for index, object := range objects {
		offsets = append(offsets, document.Len())
		fmt.Fprintf(&document, "%d 0 obj\n%s\nendobj\n", index+1, object)
	}
	xrefOffset := document.Len()
	fmt.Fprintf(&document, "xref\n0 %d\n0000000000 65535 f \n", len(offsets))
	for _, offset := range offsets[1:] {
		fmt.Fprintf(&document, "%010d 00000 n \n", offset)
	}
	fmt.Fprintf(&document, "trailer\n<< /Size %d /Root 1 0 R /Info 4 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(offsets), xrefOffset)
	path := filepath.Join(t.TempDir(), "book.pdf")
	if err := os.WriteFile(path, []byte(document.String()), 0o600); err != nil {
		t.Fatal(err)
	}

	metadata, err := ReadPDFMetadata(path)
	if err != nil {
		t.Fatalf("ReadPDFMetadata() error = %v", err)
	}
	if metadata.PageCount != 1 || metadata.Title != "EchoGallery Book" || metadata.Author != "Test Author" || metadata.Subject != "PDF metadata" {
		t.Fatalf("unexpected metadata: %+v", metadata)
	}
}

func TestIsPDF(t *testing.T) {
	if !IsPDF("Book.PDF") || IsPDF("Book.epub") {
		t.Fatal("PDF detection should be case-insensitive and extension-specific")
	}
}
