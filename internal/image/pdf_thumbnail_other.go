//go:build !windows

package image

import "context"

func renderSystemPDFPage(context.Context, string, string, int) error {
	return nil
}
