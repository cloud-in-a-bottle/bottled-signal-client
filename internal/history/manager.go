// Package history receives the message history a phone transfers to this server when it links it (link and sync):
// once signal-cli is linked with the key the phone sent for it, it waits for the phone to upload the archive,
// downloads it from Signal's CDN, and imports it.
package history

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/rs/zerolog"

	"github.com/cloud-in-a-bottle/bottled-bridge-core/events"

	"github.com/cloud-in-a-bottle/bottled-signal-client/internal/importer"
	"github.com/cloud-in-a-bottle/bottled-signal-client/internal/signalcli"
	"github.com/cloud-in-a-bottle/bottled-signal-client/internal/signalserver"
)

const (
	// How long to wait for the phone to upload the archive: it uploads attachments first (Signal's apps for up to
	// about an hour, as rate limits allow), so allow for that and some.
	waitForArchive = 90 * time.Minute
	// Each request waits this long for it.
	pollTimeout = 5 * time.Minute
	// After a failed request, the next waits this long.
	retryDelay = 15 * time.Second
)

type State string

const (
	StateIdle        State = "idle"
	StateWaiting     State = "waiting"
	StateDownloading State = "downloading"
	StateImporting   State = "importing"
	StateDone        State = "done"
	// The phone said it won't send the history.
	StateSkipped State = "skipped"
	StateFailed  State = "failed"
)

// Status is receiving the history's progress, as shown in settings and pushed as "history" events.
type Status struct {
	State  State           `json:"state"`
	Counts importer.Counts `json:"counts"`
	Error  string          `json:"error,omitempty"`
}

// Manager receives the history once, after linking.
type Manager struct {
	dir       string
	signalDir string
	serverURL string
	http      *http.Client
	imports   *importer.Manager
	broker    *events.Broker
	log       zerolog.Logger

	mu     sync.Mutex
	status Status
}

// NewManager keeps the archive being downloaded in dir. serverURL is signalserver.ChatURL, and httpClient nil, except
// in tests.
func NewManager(dir, signalDir, serverURL string, httpClient *http.Client, imports *importer.Manager, broker *events.Broker, log zerolog.Logger) (*Manager, error) {
	// A download that was in progress is no use after a restart: the key to decrypt it was only in memory.
	if err := os.RemoveAll(dir); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	return &Manager{
		dir: dir, signalDir: signalDir, serverURL: serverURL, http: httpClient, imports: imports, broker: broker,
		log: log, status: Status{State: StateIdle},
	}, nil
}

func (m *Manager) Status() Status {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.status
}

func (m *Manager) set(s Status) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.status = s
	m.broker.Publish("history", s)
}

// Receive receives the history, in the background, for the account signal-cli was just linked to (by number), with
// the key the phone sent while linking.
func (m *Manager) Receive(number string, key []byte) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.status.State == StateWaiting || m.status.State == StateDownloading || m.status.State == StateImporting {
		// Linking again while the last link's history is coming: that history is for a device that's gone.
		m.log.Warn().Msg("Linked again while receiving the history; the new link's history isn't received")
		return
	}
	m.status = Status{State: StateWaiting}
	m.broker.Publish("history", m.status)
	go m.receive(number, key)
}

func (m *Manager) receive(number string, key []byte) {
	ctx, cancel := context.WithTimeout(m.log.WithContext(context.Background()), waitForArchive+time.Hour)
	defer cancel()
	counts, err := m.run(ctx, number, key)
	var skipped skippedError
	switch {
	case errors.As(err, &skipped):
		m.log.Info().Str("reason", string(skipped.reason)).Msg("The phone isn't sending the history")
		m.set(Status{State: StateSkipped, Error: skipped.Error()})
	case err != nil:
		m.log.Err(err).Msg("Receiving the history failed")
		m.set(Status{State: StateFailed, Counts: counts, Error: err.Error()})
	default:
		m.set(Status{State: StateDone, Counts: counts})
	}
}

// skippedError is the phone saying it won't send the history.
type skippedError struct {
	reason signalserver.TransferArchiveError
}

func (e skippedError) Error() string {
	if e.reason == signalserver.RelinkRequested {
		return "your phone asked for this server to be linked again"
	}
	return "your phone didn't send the history"
}

func (m *Manager) run(ctx context.Context, number string, key []byte) (importer.Counts, error) {
	creds, err := signalcli.ReadDeviceCredentials(m.signalDir, number)
	if err != nil {
		return importer.Counts{}, err
	}
	client, err := signalserver.NewClient(m.serverURL, m.http, creds.ACI, creds.DeviceID, creds.Password)
	if err != nil {
		return importer.Counts{}, err
	}
	archive, err := m.waitForArchive(ctx, client)
	if err != nil {
		return importer.Counts{}, err
	}

	m.set(Status{State: StateDownloading})
	dir, err := os.MkdirTemp(m.dir, "history-")
	if err != nil {
		return importer.Counts{}, err
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "archive")
	f, err := os.Create(path)
	if err != nil {
		return importer.Counts{}, err
	}
	err = client.Download(ctx, archive.CDN, archive.Key, f)
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return importer.Counts{}, fmt.Errorf("downloading the history: %w", err)
	}

	m.set(Status{State: StateImporting})
	counts, err := m.imports.ImportTransfer(ctx, path, key, client, dir)
	if err != nil {
		return counts, fmt.Errorf("importing the history: %w", err)
	}
	return counts, nil
}

// waitForArchive waits for the phone to upload the history archive, through failed requests, until waitForArchive
// has passed.
func (m *Manager) waitForArchive(ctx context.Context, client *signalserver.Client) (*signalserver.TransferArchive, error) {
	deadline := time.Now().Add(waitForArchive)
	for time.Now().Before(deadline) {
		archive, err := client.WaitForTransferArchive(ctx, pollTimeout)
		switch {
		case err == nil && archive == nil:
			continue
		case err == nil && archive.Error != "":
			return nil, skippedError{archive.Error}
		case err == nil:
			return archive, nil
		case signalserver.IsStatus(err, http.StatusUnauthorized) || signalserver.IsStatus(err, http.StatusForbidden):
			return nil, fmt.Errorf("signal's server refused this device: %w", err)
		case ctx.Err() != nil:
			return nil, ctx.Err()
		}
		zerolog.Ctx(ctx).Warn().Err(err).Msg("Waiting for the history failed; trying again")
		delay := retryDelay
		var se *signalserver.StatusError
		if errors.As(err, &se) {
			delay = max(delay, se.RetryAfter)
		}
		select {
		case <-time.After(delay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return nil, errors.New("your phone didn't send the history in time")
}
