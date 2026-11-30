package download

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/oakestra/oakestra/installer/internal/iotools"
	"github.com/spf13/afero"
)

const defaultTimeout = 10 * time.Minute

func withDefaultTimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	if _, hasDeadline := ctx.Deadline(); hasDeadline {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, defaultTimeout)
}

func getResponse(ctx context.Context, url string) (*http.Response, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}

	response, err := http.DefaultClient.Do(request)
	if err != nil {
		return nil, err
	}
	if response.StatusCode >= 200 && response.StatusCode < 300 {
		return response, nil
	}

	defer func() { _ = response.Body.Close() }()
	body, _ := io.ReadAll(io.LimitReader(response.Body, 10*1024))
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	preview := strings.TrimSpace(string(body))
	if len(preview) > 100 {
		preview = preview[:100] + "..."
	}
	if preview != "" {
		return nil, fmt.Errorf("GET %s returned %s: %q", url, response.Status, preview)
	}
	return nil, fmt.Errorf("GET %s returned %s", url, response.Status)
}

// ReaderWrapper wraps a download stream and returns its cleanup function.
// totalBytes is negative when the response size is unknown.
type ReaderWrapper func(ctx context.Context, source io.Reader, totalBytes int64) (reader io.Reader, cleanup func())

func GetFile(ctx context.Context, url, dstPath string, perm os.FileMode, wrappers ...ReaderWrapper) error {
	return GetFileInFs(ctx, afero.NewOsFs(), url, dstPath, perm, wrappers...)
}

func GetFileInFs(ctx context.Context, fs afero.Fs, url, dstPath string, perm os.FileMode, wrappers ...ReaderWrapper) error {
	ctx, cancel := withDefaultTimeout(ctx)
	defer cancel()

	response, err := getResponse(ctx, url)
	if err != nil {
		return err
	}
	defer func() { _ = response.Body.Close() }()

	var source io.Reader = response.Body
	for _, wrap := range wrappers {
		reader, cleanup := wrap(ctx, source, response.ContentLength)
		if cleanup != nil {
			defer cleanup()
		}
		source = reader
	}

	return iotools.WriteFileAtomicInFs(ctx, fs, dstPath, perm, source)
}

func GetBytes(ctx context.Context, url string) ([]byte, error) {
	ctx, cancel := withDefaultTimeout(ctx)
	defer cancel()

	response, err := getResponse(ctx, url)
	if err != nil {
		return nil, err
	}
	defer func() { _ = response.Body.Close() }()

	return io.ReadAll(response.Body)
}

func GetText(ctx context.Context, url string) (string, error) {
	data, err := GetBytes(ctx, url)
	if err != nil {
		return "", err
	}

	return strings.TrimSpace(string(data)), nil
}
