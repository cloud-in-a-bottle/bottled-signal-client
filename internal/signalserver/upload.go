package signalserver

import (
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
)

// UploadForm is where to upload one file to Signal's CDN (Signal-Server's AttachmentDescriptorV3).
type UploadForm struct {
	// 2 for resumable uploads to Google Cloud Storage, 3 for TUS.
	CDN int `json:"cdn"`
	// What the uploaded file is known by: an attachment pointer's CDN key.
	Key                  string            `json:"key"`
	Headers              map[string]string `json:"headers"`
	SignedUploadLocation string            `json:"signedUploadLocation"`
}

// NewUploadForm asks for a form for a file of size bytes. It's rate-limited, by number and by bytes; a 413 means the
// file is too large to send.
func (c *Client) NewUploadForm(ctx context.Context, size int64) (UploadForm, error) {
	var form UploadForm
	_, err := c.call(ctx, http.MethodGet, "/v4/attachments/form/upload?uploadLength="+strconv.FormatInt(size, 10), nil, &form)
	if err == nil && form.CDN != 2 && form.CDN != 3 {
		err = fmt.Errorf("signal's server gave an upload form for an unknown CDN (%d)", form.CDN)
	}
	return form, err
}

// Upload sends the size bytes src holds to the form's location in one go. digest is their SHA-256, which CDN3 checks.
func (c *Client) Upload(ctx context.Context, form UploadForm, src io.ReadSeeker, size int64, digest []byte) error {
	switch form.CDN {
	case 3:
		// TUS creation-with-upload.
		resp, err := c.cdnRequest(ctx, http.MethodPost, form.SignedUploadLocation, form.Headers, map[string]string{
			"Tus-Resumable":            "1.0.0",
			"Upload-Length":            strconv.FormatInt(size, 10),
			"Content-Type":             "application/offset+octet-stream",
			"x-signal-checksum-sha256": base64.StdEncoding.EncodeToString(digest),
		}, src, size)
		if err != nil {
			return err
		}
		_ = resp.Body.Close()
		if offset := resp.Header.Get("Upload-Offset"); offset != "" && offset != strconv.FormatInt(size, 10) {
			return fmt.Errorf("the CDN stored %s of %d bytes", offset, size)
		}
		return nil
	case 2:
		// A resumable upload: create it, then send everything to where it says.
		resp, err := c.cdnRequest(ctx, http.MethodPost, form.SignedUploadLocation, form.Headers, map[string]string{
			"Content-Type": "application/octet-stream",
		}, nil, 0)
		if err != nil {
			return err
		}
		_ = resp.Body.Close()
		location, err := resp.Location()
		if err != nil {
			return fmt.Errorf("the CDN didn't say where to upload to: %w", err)
		}
		resp, err = c.cdnRequest(ctx, http.MethodPut, location.String(), nil, map[string]string{
			"Content-Range": fmt.Sprintf("bytes 0-%d/%d", size-1, size),
		}, src, size)
		if err != nil {
			return err
		}
		return resp.Body.Close()
	}
	return fmt.Errorf("unknown CDN %d", form.CDN)
}

func (c *Client) cdnRequest(ctx context.Context, method, location string, formHeaders, headers map[string]string, body io.ReadSeeker, size int64) (*http.Response, error) {
	if body != nil {
		if _, err := body.Seek(0, io.SeekStart); err != nil {
			return nil, err
		}
	}
	var reader io.Reader
	if body != nil {
		reader = io.LimitReader(body, size)
	}
	req, err := http.NewRequestWithContext(ctx, method, location, reader)
	if err != nil {
		return nil, err
	}
	req.ContentLength = size
	if body == nil {
		req.Body = http.NoBody
	}
	for k, v := range formHeaders {
		if !strings.EqualFold(k, "host") {
			req.Header.Set(k, v)
		}
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	req.Header.Set("User-Agent", userAgent)
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		_ = resp.Body.Close()
		return nil, statusError(resp, req.URL.Host)
	}
	return resp, nil
}
