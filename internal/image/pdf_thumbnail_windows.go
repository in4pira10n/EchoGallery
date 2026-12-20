package image

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"unicode/utf16"
)

// Windows ships a PDF renderer even when Poppler and Ghostscript are absent.
func renderSystemPDFPage(ctx context.Context, source, destination string, edge int) error {
	const script = `
$ErrorActionPreference = 'Stop'
Add-Type -AssemblyName System.Runtime.WindowsRuntime
$null = [Windows.Storage.StorageFile, Windows.Storage, ContentType=WindowsRuntime]
$null = [Windows.Data.Pdf.PdfDocument, Windows.Data.Pdf, ContentType=WindowsRuntime]
$renderOptionsType = [Windows.Data.Pdf.PdfPageRenderOptions, Windows.Data.Pdf, ContentType=WindowsRuntime]
$streamType = [Windows.Storage.Streams.InMemoryRandomAccessStream, Windows.Storage.Streams, ContentType=WindowsRuntime]
$null = [Windows.Graphics.Imaging.BitmapEncoder, Windows.Graphics.Imaging, ContentType=WindowsRuntime]
$actionType = [Windows.Foundation.IAsyncAction, Windows.Foundation, ContentType=WindowsRuntime]
$taskMethods = [System.WindowsRuntimeSystemExtensions].GetMethods() | Where-Object {
    $_.Name -eq 'AsTask' -and $_.GetParameters().Count -eq 1
}
$asActionTask = $taskMethods | Where-Object {
    -not $_.IsGenericMethod -and $_.GetParameters()[0].ParameterType -eq $actionType
} | Select-Object -First 1
$asTask = $taskMethods | Where-Object {
    $_.IsGenericMethod -and
    $_.GetParameters()[0].ParameterType.Name -like 'IAsyncOperation?1'
} | Select-Object -First 1
function Await-Result($operation, [Type]$type) {
    $task = $asTask.MakeGenericMethod($type).Invoke($null, @($operation))
    $task.GetAwaiter().GetResult()
}
$file = Await-Result ([Windows.Storage.StorageFile]::GetFileFromPathAsync($env:EG_PDF_SOURCE)) ([Windows.Storage.StorageFile])
$pdf = Await-Result ([Windows.Data.Pdf.PdfDocument]::LoadFromFileAsync($file)) ([Windows.Data.Pdf.PdfDocument])
$page = $pdf.GetPage(0)
$stream = $streamType::new()
try {
    $size = $page.Size
    $scale = [double]$env:EG_PDF_EDGE / [Math]::Max($size.Width, $size.Height)
    $options = $renderOptionsType::new()
    $options.DestinationWidth = [uint32][Math]::Max(1, [Math]::Round($size.Width * $scale))
    $options.DestinationHeight = [uint32][Math]::Max(1, [Math]::Round($size.Height * $scale))
    $options.BitmapEncoderId = [Windows.Graphics.Imaging.BitmapEncoder]::PngEncoderId
    $render = $page.RenderToStreamAsync($stream, $options)
    $task = $asActionTask.Invoke($null, @($render))
    $task.GetAwaiter().GetResult()
    $inputStream = [System.IO.WindowsRuntimeStreamExtensions]::AsStreamForRead($stream.GetInputStreamAt(0))
    try {
        $outputStream = [System.IO.File]::Create($env:EG_PDF_DESTINATION)
        try { $inputStream.CopyTo($outputStream) } finally { $outputStream.Dispose() }
    } finally { $inputStream.Dispose() }
} finally {
    $stream.Dispose()
    $page.Dispose()
}
`
	// Windows PowerShell accepts UTF-16LE through -EncodedCommand, preserving
	// multiline scripts through the Windows executable argument parser.
	units := utf16.Encode([]rune(script))
	payload := make([]byte, len(units)*2)
	for i, unit := range units {
		binary.LittleEndian.PutUint16(payload[i*2:], unit)
	}
	executable := "powershell.exe"
	if root := os.Getenv("SystemRoot"); root != "" {
		executable = filepath.Join(root, "System32", "WindowsPowerShell", "v1.0", executable)
	}
	cmd := exec.CommandContext(ctx, executable, "-NoLogo", "-NoProfile", "-NonInteractive",
		"-EncodedCommand", base64.StdEncoding.EncodeToString(payload))
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	cmd.Env = append(os.Environ(), "EG_PDF_SOURCE="+source, "EG_PDF_DESTINATION="+destination, "EG_PDF_EDGE="+strconv.Itoa(edge))
	if output, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("Windows PDF renderer: %w: %s", err, strings.TrimSpace(string(output)))
	}
	return nil
}
