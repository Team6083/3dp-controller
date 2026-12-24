package bambu

import (
	"3dp-controller/internal/printer"
	"context"
	"io"
	"net/http"
)

// LatestThumbnail proxies the current task's plate cover image (a presigned
// S3 URL from the cloud task-detail response) and writes it to w. It
// implements printer.Thumbnailer.
//
// Unlike Moonraker (which serves thumbnails from its own file server via a
// relative path), Bambu cloud hands back an already-absolute, pre-signed
// URL, so this just proxies that URL directly rather than joining it onto
// the printer's own base URL.
func (m *Monitor) LatestThumbnail(ctx context.Context, w io.Writer) (string, error) {
	m.mu.RLock()
	url := m.latestThumbnailUrl
	m.mu.RUnlock()

	if url == "" {
		return "", printer.ErrNoThumbnail
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", err
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", printer.ErrNoThumbnail
	}

	contentType := resp.Header.Get("Content-Type")

	if _, err = io.Copy(w, resp.Body); err != nil {
		return contentType, err
	}

	return contentType, nil
}
