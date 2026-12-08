package signalserver

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"
)

// cdnURLs are Signal's CDNs, by number (Signal-Android's SignalServiceConfiguration).
var cdnURLs = map[int]string{0: "https://cdn.signal.org", 2: "https://cdn2.signal.org", 3: "https://cdn3.signal.org"}

// TransferArchive is where the primary device uploaded this (newly linked) device's history archive, or why it
// didn't.
type TransferArchive struct {
	CDN   int
	Key   string
	Error TransferArchiveError
}

// WaitForTransferArchive waits up to timeout for the primary device to upload this device's history archive,
// returning nil if it hasn't in that time. Only a device that was linked with link and sync gets one.
func (c *Client) WaitForTransferArchive(ctx context.Context, timeout time.Duration) (*TransferArchive, error) {
	var archive transferArchive
	ctx, cancel := context.WithTimeout(ctx, timeout+30*time.Second)
	defer cancel()
	path := fmt.Sprintf("/v1/devices/transfer_archive?timeout=%d", int(timeout.Seconds()))
	found, err := c.call(ctx, http.MethodGet, path, nil, &archive)
	if err != nil || !found {
		return nil, err
	}
	if archive.Error == "" && archive.Key == "" {
		return nil, fmt.Errorf("GET %s: neither an archive nor an error", path)
	}
	return &TransferArchive{CDN: archive.CDN, Key: archive.Key, Error: archive.Error}, nil
}

// Download writes the file uploaded to the CDN with the number and key to w. Files on the CDN are encrypted, and
// fetched without signing in. A 404 means it's gone (the CDN keeps files for a few weeks) or was never there.
func (c *Client) Download(ctx context.Context, cdn int, key string, w io.Writer) error {
	base := c.cdnBase
	if base == "" {
		var ok bool
		if base, ok = cdnURLs[cdn]; !ok {
			return fmt.Errorf("unknown CDN %d", cdn)
		}
	}
	location := base + "/attachments/" + url.PathEscape(key)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, location, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", userAgent)
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return statusError(resp, req.URL.Host)
	}
	_, err = io.Copy(w, resp.Body)
	return err
}
