package image

import (
	"context"
	"fmt"
	stdimage "image"
	stdDraw "image/draw"
	"image/png"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"

	"github.com/pdfcpu/pdfcpu/pkg/api"
	"golang.org/x/image/draw"
)

const PDFCoverThumbnailKey = "pdf-cover-square"

var pdfCoverRenders sync.Map

// GeneratePDFCoverThumbnail center-crops the first page to fill a square,
// matching the photo wall's cover fit.
func GeneratePDFCoverThumbnail(ctx context.Context, sourcePath, destPath string, maxEdge int) error {
	if strings.TrimSpace(sourcePath) == "" {
		return fmt.Errorf("PDF source path is empty")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	// On-demand requests and batch workers can use different service instances.
	// Coordinate by the destination they share and let canceled callers leave.
	done := make(chan struct{})
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		active, found := pdfCoverRenders.LoadOrStore(destPath, done)
		if !found {
			break
		}
		select {
		case <-active.(chan struct{}):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	defer func() {
		pdfCoverRenders.Delete(destPath)
		close(done)
	}()
	if info, err := os.Stat(destPath); err == nil && info.Mode().IsRegular() && info.Size() > 0 {
		return nil
	}
	sourcePath, err := filepath.Abs(sourcePath)
	if err != nil {
		return err
	}
	if maxEdge <= 0 {
		maxEdge = DefaultThumbnailLongEdge
	}
	tempDir, err := os.MkdirTemp("", "echogallery-pdf-cover-")
	if err != nil {
		return fmt.Errorf("create PDF cover workspace: %w", err)
	}
	defer os.RemoveAll(tempDir)

	pngPath := filepath.Join(tempDir, "page.png")
	if err := renderFirstPDFPage(ctx, sourcePath, pngPath, maxEdge*2); err != nil {
		return err
	}
	file, err := os.Open(pngPath)
	if err != nil {
		return fmt.Errorf("open rendered PDF page: %w", err)
	}
	page, decodeErr := png.Decode(file)
	closeErr := file.Close()
	if decodeErr != nil {
		return fmt.Errorf("decode rendered PDF page: %w", decodeErr)
	}
	if closeErr != nil {
		return fmt.Errorf("close rendered PDF page: %w", closeErr)
	}

	bounds := page.Bounds()
	side := min(bounds.Dx(), bounds.Dy())
	offset := bounds.Min.Add(stdimage.Pt((bounds.Dx()-side)/2, (bounds.Dy()-side)/2))
	crop := stdimage.Rectangle{Min: offset, Max: offset.Add(stdimage.Pt(side, side))}
	square := stdimage.NewRGBA(stdimage.Rect(0, 0, maxEdge, maxEdge))
	draw.ApproxBiLinear.Scale(square, square.Bounds(), page, crop, stdDraw.Src, nil)
	if err := os.MkdirAll(filepath.Dir(destPath), 0755); err != nil {
		return err
	}
	output, err := os.CreateTemp(filepath.Dir(destPath), ".pdf-cover-*.webp")
	if err != nil {
		return err
	}
	defer os.Remove(output.Name())
	encodeErr := encodeImage(output, square, 72, 4)
	closeErr = output.Close()
	if encodeErr != nil {
		return encodeErr
	}
	if closeErr != nil {
		return closeErr
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return os.Rename(output.Name(), destPath)
}

func renderFirstPDFPage(ctx context.Context, sourcePath, pngPath string, maxEdge int) error {
	tempPrefix := strings.TrimSuffix(pngPath, filepath.Ext(pngPath))
	var failures []string
	if executable, err := findPDFRenderer("pdftoppm"); err == nil {
		args := []string{"-f", "1", "-l", "1", "-singlefile", "-cropbox", "-scale-to", strconv.Itoa(maxEdge), "-png", sourcePath, tempPrefix}
		if output, runErr := exec.CommandContext(ctx, executable, args...).CombinedOutput(); runErr == nil {
			if _, statErr := os.Stat(pngPath); statErr == nil {
				return nil
			}
		} else {
			failures = append(failures, fmt.Sprintf("pdftoppm: %v %s", runErr, strings.TrimSpace(string(output))))
		}
	}
	if runtime.GOOS == "windows" && ctx.Err() == nil {
		_ = os.Remove(pngPath)
		if err := renderSystemPDFPage(ctx, sourcePath, pngPath, maxEdge); err != nil {
			failures = append(failures, err.Error())
		} else if info, err := os.Stat(pngPath); err == nil && info.Size() > 0 {
			return nil
		} else {
			failures = append(failures, "Windows PDF renderer produced no output")
		}
	}
	for _, name := range []string{"gs", "gswin64c", "gswin32c"} {
		if err := ctx.Err(); err != nil {
			return err
		}
		executable, err := findPDFRenderer(name)
		if err != nil {
			continue
		}
		geometry, err := pdfPageRasterGeometry(sourcePath, maxEdge)
		if err != nil {
			failures = append(failures, fmt.Sprintf("read first PDF page geometry: %v", err))
			break
		}
		_ = os.Remove(pngPath)
		args := []string{"-dSAFER", "-dBATCH", "-dNOPAUSE", "-sDEVICE=png16m", "-dFirstPage=1", "-dLastPage=1",
			"-r72", "-dUseCropBox", "-dFIXEDMEDIA", "-dPDFFitPage", "-g" + geometry, "-sOutputFile=" + pngPath, sourcePath}
		output, runErr := exec.CommandContext(ctx, executable, args...).CombinedOutput()
		if runErr == nil {
			if _, statErr := os.Stat(pngPath); statErr == nil {
				return nil
			}
		}
		if runErr != nil {
			failures = append(failures, fmt.Sprintf("%s: %v %s", name, runErr, strings.TrimSpace(string(output))))
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(failures) == 0 {
		return fmt.Errorf("render PDF cover: install Poppler (pdftoppm) or Ghostscript")
	}
	return fmt.Errorf("render PDF cover: %s", strings.Join(failures, "; "))
}

// Keep the fallback raster bounded without fitting the page into a white square.
func pdfPageRasterGeometry(path string, maxEdge int) (string, error) {
	doc, err := api.ReadContextFile(path)
	if err != nil {
		return "", err
	}
	_, _, attrs, err := doc.PageDict(1, false)
	if err != nil {
		return "", err
	}
	box := attrs.CropBox
	if box == nil {
		box = attrs.MediaBox
	}
	if box == nil || box.Width() <= 0 || box.Height() <= 0 {
		return "", fmt.Errorf("invalid page bounds")
	}
	width, height := box.Width(), box.Height()
	if attrs.Rotate%180 != 0 {
		width, height = height, width
	}
	scale := float64(maxEdge) / max(width, height)
	return fmt.Sprintf("%dx%d", max(1, int(math.Round(width*scale))), max(1, int(math.Round(height*scale)))), nil
}

func findPDFRenderer(name string) (string, error) {
	if path, err := exec.LookPath(name); err == nil {
		return path, nil
	}
	paths := map[string][]string{
		"pdftoppm": {"/opt/homebrew/bin/pdftoppm", "/usr/local/bin/pdftoppm", "/opt/local/bin/pdftoppm"},
		"gs":       {"/opt/homebrew/bin/gs", "/usr/local/bin/gs", "/opt/local/bin/gs"},
	}
	for _, path := range paths[name] {
		if info, err := os.Stat(path); err == nil && !info.IsDir() {
			return path, nil
		}
	}
	return "", exec.ErrNotFound
}
