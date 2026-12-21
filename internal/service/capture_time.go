package service

import (
	"context"
	"io/fs"
	"time"

	imgpkg "echogallery/internal/image"
)

// captureTime uses the file timestamps only when the media has no usable date.
func captureTime(path string, info fs.FileInfo, embedded time.Time) time.Time {
	if !embedded.IsZero() {
		return embedded
	}
	modified := info.ModTime()
	if created := fileCreationTime(path, info); !created.IsZero() && (modified.IsZero() || created.Before(modified)) {
		return created
	}
	return modified
}

func extractImageCaptureMetadata(ctx context.Context, path, name string, info fs.FileInfo) (*imgpkg.Meta, error) {
	meta, err := imgpkg.ExtractMetaFromPathContext(ctx, path, name, time.Time{})
	if err != nil {
		return nil, err
	}
	if meta.TakenAt.IsZero() {
		meta.TakenAt = captureTime(path, info, time.Time{})
		if imgpkg.IsHEIFMimeType(meta.MimeType) && meta.EXIF != nil {
			meta.EXIF.TakenAt = meta.TakenAt
		}
	}
	return meta, nil
}
