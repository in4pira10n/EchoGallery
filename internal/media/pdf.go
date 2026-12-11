package media

import (
	"path/filepath"
	"strings"

	"github.com/pdfcpu/pdfcpu/pkg/api"
)

const PDFMimeType = "application/pdf"

type PDFMetadata struct {
	PageCount    int
	Title        string
	Author       string
	Subject      string
	Creator      string
	Producer     string
	CreationDate string
	Keywords     string
}

func IsPDF(filename string) bool {
	return strings.EqualFold(filepath.Ext(filename), ".pdf")
}

// ReadPDFMetadata validates the document structure and reads its catalog info.
func ReadPDFMetadata(path string) (*PDFMetadata, error) {
	ctx, err := api.ReadContextFile(path)
	if err != nil {
		return nil, err
	}
	xref := ctx.XRefTable
	return &PDFMetadata{
		PageCount:    xref.PageCount,
		Title:        cleanPDFMetadata(xref.Title),
		Author:       cleanPDFMetadata(xref.Author),
		Subject:      cleanPDFMetadata(xref.Subject),
		Creator:      cleanPDFMetadata(xref.Creator),
		Producer:     cleanPDFMetadata(xref.Producer),
		CreationDate: cleanPDFMetadata(xref.CreationDate),
		Keywords:     cleanPDFMetadata(xref.Keywords),
	}, nil
}

func cleanPDFMetadata(value string) string {
	value = strings.TrimSpace(strings.ToValidUTF8(value, "�"))
	if runes := []rune(value); len(runes) > 1024 {
		value = string(runes[:1024])
	}
	return value
}
