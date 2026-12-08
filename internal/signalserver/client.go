// Package signalserver talks to Signal's servers directly, for what signal-cli doesn't do: linking a device with
// message history ("link and sync"), which needs the primary to send the new device a key while linking, then upload an
// archive of its history (and the attachments in it) for the device to restore.
//
// Endpoints and shapes follow Signal-Server's DeviceController, ProvisioningController and AttachmentControllerV4, and
// Signal-Android's LinkDeviceApi and CdnApi.
package signalserver

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

// ChatURL is Signal's API server.
const ChatURL = "https://chat.signal.org"

const userAgent = "bottled-signal-client"

// Signal's own root certificates (from libsignal's rust/net/res), which chat.signal.org and the cdn*.signal.org hosts
// use instead of a public CA's.
//
//go:embed certs/*.cer
var certs embed.FS

// Client makes requests as one device of an account.
type Client struct {
	base     string
	http     *http.Client
	username string
	password string
	// Where downloads go instead of Signal's CDNs: a fake's base, which serves them too.
	cdnBase string
}

// NewClient signs in as the given device of the account with the ACI. base is ChatURL, or in tests a fake's, which
// then serves the CDNs too; client is nil for one that trusts Signal's certificates.
func NewClient(base string, client *http.Client, aci string, deviceID int, password string) (*Client, error) {
	if client == nil {
		var err error
		if client, err = signalHTTPClient(); err != nil {
			return nil, err
		}
	}
	c := &Client{base: base, http: client, username: fmt.Sprintf("%s.%d", aci, deviceID), password: password}
	if base != ChatURL {
		c.cdnBase = base
	}
	return c, nil
}

// signalHTTPClient trusts the system's roots, for uploads that go to a public cloud's storage, and Signal's.
func signalHTTPClient() (*http.Client, error) {
	pool, err := x509.SystemCertPool()
	if err != nil {
		return nil, err
	}
	entries, err := certs.ReadDir("certs")
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		der, err := certs.ReadFile("certs/" + e.Name())
		if err != nil {
			return nil, err
		}
		cert, err := x509.ParseCertificate(der)
		if err != nil {
			return nil, fmt.Errorf("parsing %s: %w", e.Name(), err)
		}
		pool.AddCert(cert)
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.TLSClientConfig = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
	return &http.Client{Transport: transport}, nil
}

// StatusError is a response with an unexpected status.
type StatusError struct {
	Method, Path string
	Code         int
	// From a 429's Retry-After, if it had one.
	RetryAfter time.Duration
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("%s %s: HTTP %d", e.Method, e.Path, e.Code)
}

// IsStatus reports whether err is a response with that status.
func IsStatus(err error, code int) bool {
	var se *StatusError
	return errors.As(err, &se) && se.Code == code
}

func statusError(resp *http.Response, path string) *StatusError {
	e := &StatusError{Method: resp.Request.Method, Path: path, Code: resp.StatusCode}
	if seconds, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil {
		e.RetryAfter = time.Duration(seconds) * time.Second
	}
	return e
}

// call makes an authenticated API request with an optional JSON body, decoding a 200's JSON into out (if not nil). It
// reports false, with no error, for a 204.
func (c *Client) call(ctx context.Context, method, path string, body, out any) (bool, error) {
	var reader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return false, err
		}
		reader = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, reader)
	if err != nil {
		return false, err
	}
	req.SetBasicAuth(c.username, c.password)
	req.Header.Set("User-Agent", userAgent)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusNoContent:
		return false, nil
	case resp.StatusCode < 200 || resp.StatusCode > 299:
		return false, statusError(resp, path)
	case out == nil:
		return true, nil
	}
	if err = json.NewDecoder(resp.Body).Decode(out); err != nil {
		return false, fmt.Errorf("%s %s: reading the response: %w", method, path, err)
	}
	return true, nil
}

// LinkToken authorizes one new device to link to the account.
type LinkToken struct {
	VerificationCode string `json:"verificationCode"`
	// For waiting for the device that uses it.
	TokenIdentifier string `json:"tokenIdentifier"`
}

// NewLinkToken gets a token for the provisioning message. Only the primary device may.
func (c *Client) NewLinkToken(ctx context.Context) (LinkToken, error) {
	var token LinkToken
	_, err := c.call(ctx, http.MethodGet, "/v1/devices/provisioning/code", nil, &token)
	if err == nil && (token.VerificationCode == "" || token.TokenIdentifier == "") {
		err = errors.New("signal's server gave an empty device link token")
	}
	return token, err
}

// SendProvisioningMessage sends an encrypted ProvisionEnvelope to the device waiting at the provisioning address
// from its QR code.
func (c *Client) SendProvisioningMessage(ctx context.Context, address string, envelope []byte) error {
	body := struct {
		Body string `json:"body"`
	}{base64.StdEncoding.EncodeToString(envelope)}
	_, err := c.call(ctx, http.MethodPut, "/v1/provisioning/"+url.PathEscape(address), body, nil)
	return err
}

// LinkedDevice is a newly linked device. (Its name and creation time are encrypted, and not needed here.)
type LinkedDevice struct {
	ID             int `json:"id"`
	RegistrationID int `json:"registrationId"`
}

// WaitForLinkedDevice waits up to timeout for the device given the token to finish linking, returning nil if it
// doesn't in that time.
func (c *Client) WaitForLinkedDevice(ctx context.Context, tokenIdentifier string, timeout time.Duration) (*LinkedDevice, error) {
	var device LinkedDevice
	path := fmt.Sprintf("/v1/devices/wait_for_linked_device/%s?timeout=%d", url.PathEscape(tokenIdentifier), int(timeout.Seconds()))
	ctx, cancel := context.WithTimeout(ctx, timeout+30*time.Second)
	defer cancel()
	found, err := c.call(ctx, http.MethodGet, path, nil, &device)
	if err != nil || !found {
		return nil, err
	}
	return &device, nil
}

// TransferArchiveError is what a device waiting for its history is told instead of where to find it.
type TransferArchiveError string

const (
	// The device should stop waiting and start without history.
	ContinueWithoutUpload TransferArchiveError = "CONTINUE_WITHOUT_UPLOAD"
	// The primary device wants the device to be linked again.
	RelinkRequested TransferArchiveError = "RELINK_REQUESTED"
)

type transferArchiveRequest struct {
	DestinationDeviceID             int             `json:"destinationDeviceId"`
	DestinationDeviceRegistrationID int             `json:"destinationDeviceRegistrationId"`
	TransferArchive                 transferArchive `json:"transferArchive"`
}

// transferArchive is either where the archive is (cdn and key) or an error; the server tells them apart by their
// fields.
type transferArchive struct {
	CDN   int                  `json:"cdn,omitempty"`
	Key   string               `json:"key,omitempty"`
	Error TransferArchiveError `json:"error,omitempty"`
}

// SetTransferArchive tells the new device where its history archive was uploaded.
func (c *Client) SetTransferArchive(ctx context.Context, device LinkedDevice, cdn int, key string) error {
	_, err := c.call(ctx, http.MethodPut, "/v1/devices/transfer_archive", transferArchiveRequest{
		DestinationDeviceID: device.ID, DestinationDeviceRegistrationID: device.RegistrationID,
		TransferArchive: transferArchive{CDN: cdn, Key: key},
	}, nil)
	return err
}

// SetTransferArchiveError tells the new device there won't be an archive.
func (c *Client) SetTransferArchiveError(ctx context.Context, device LinkedDevice, reason TransferArchiveError) error {
	_, err := c.call(ctx, http.MethodPut, "/v1/devices/transfer_archive", transferArchiveRequest{
		DestinationDeviceID: device.ID, DestinationDeviceRegistrationID: device.RegistrationID,
		TransferArchive: transferArchive{Error: reason},
	}, nil)
	return err
}
