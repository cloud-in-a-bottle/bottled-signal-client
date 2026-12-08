// Package linking links devices to the account. A device that can restore history while linking ("link and sync":
// Signal Desktop, iPad, and phones linking as a secondary device) is sent everything here: it's linked with a key for
// it, then given an archive of the history, encrypted with that key, and the attachments in it, uploaded to Signal's
// CDN. signal-cli can't do that (it links without the key), so this does the linking itself, with the account's keys
// from signal-cli's storage; a device that can't take history is linked by signal-cli, as before.
package linking

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net/http"
	"os"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog"

	"github.com/cloud-in-a-bottle/bottled-bridge-core/bridge"
	"github.com/cloud-in-a-bottle/bottled-bridge-core/events"

	"github.com/cloud-in-a-bottle/bottled-signal-client/internal/connector"
	"github.com/cloud-in-a-bottle/bottled-signal-client/internal/exporter"
	"github.com/cloud-in-a-bottle/bottled-signal-client/internal/signalcli"
	"github.com/cloud-in-a-bottle/bottled-signal-client/internal/signalserver"
)

type State string

const (
	StateIdle State = "idle"
	// The device was sent what it needs, and is finishing linking.
	StateWaiting State = "waiting"
	// Uploading the attachments the history has.
	StateAttachments State = "attachments"
	// Writing the history archive, then uploading it.
	StateArchive State = "archive"
	StateDone    State = "done"
	// The device starts without history; Error says why.
	StateFailed State = "failed"
)

// Status is the progress of sending a newly linked device its history, pushed as "link" events.
type Status struct {
	State               State           `json:"state"`
	AttachmentsTotal    int             `json:"attachments_total"`
	AttachmentsUploaded int             `json:"attachments_uploaded"`
	Counts              exporter.Counts `json:"counts"`
	Error               string          `json:"error,omitempty"`
}

func (s Status) busy() bool {
	return s.State == StateWaiting || s.State == StateAttachments || s.State == StateArchive
}

var (
	ErrBusy        = errors.New("a device is already being linked; wait until it has its history")
	ErrNotLoggedIn = errors.New("this server has no Signal account to link devices to")
	ErrLinked      = errors.New("this server is a linked device: link other devices from your phone, the primary " +
		"device")
)

// UserError is a problem with the link or the account that the person linking can do something about.
type UserError struct{ msg string }

func (e UserError) Error() string { return e.msg }

// Manager links one device with history at a time.
type Manager struct {
	dir       string
	signalDir string
	serverURL string
	http      *http.Client
	svc       *bridge.Service
	exports   *exporter.Manager
	broker    *events.Broker
	log       zerolog.Logger

	mu     sync.Mutex
	status Status
}

// NewManager keeps its files being uploaded in dir. serverURL is signalserver.ChatURL, and httpClient nil, except in
// tests.
func NewManager(dir, signalDir, serverURL string, httpClient *http.Client, svc *bridge.Service, exports *exporter.Manager, broker *events.Broker, log zerolog.Logger) (*Manager, error) {
	// What was being uploaded is no use after a restart.
	if err := os.RemoveAll(dir); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	return &Manager{
		dir: dir, signalDir: signalDir, serverURL: serverURL, http: httpClient, svc: svc, exports: exports,
		broker: broker, log: log, status: Status{State: StateIdle},
	}, nil
}

func (m *Manager) Status() Status {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.status
}

func (m *Manager) update(change func(*Status)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	change(&m.status)
	m.broker.Publish("link", m.status)
}

// Link links the device that showed the link (as a QR code). For a device that can take history, it returns once the
// device has been sent what it needs to link, and sends it the history in the background.
func (m *Manager) Link(ctx context.Context, uri string) error {
	link, err := signalserver.ParseDeviceLink(uri)
	if err != nil {
		return UserError{err.Error()}
	}
	login := m.svc.CurrentLogin(ctx)
	if login == nil {
		return ErrNotLoggedIn
	}
	cl := login.Client.(*connector.Client)
	if cl.Linked() {
		return ErrLinked
	}
	if !link.LinkAndSync {
		return cl.Account().AddDevice(ctx, uri)
	}

	m.mu.Lock()
	if m.status.busy() {
		m.mu.Unlock()
		return ErrBusy
	}
	m.status = Status{State: StateWaiting}
	m.broker.Publish("link", m.status)
	m.mu.Unlock()
	client, token, key, err := m.provision(ctx, cl, link)
	if err != nil {
		// The device wasn't linked: there's nothing to show for it.
		m.update(func(s *Status) { *s = Status{State: StateIdle} })
		return err
	}
	go m.sendHistory(cl, client, token, key)
	return nil
}

// provision sends the device the account's keys and a new key for its history archive.
func (m *Manager) provision(ctx context.Context, cl *connector.Client, link signalserver.DeviceLink) (*signalserver.Client, signalserver.LinkToken, []byte, error) {
	var token signalserver.LinkToken
	secrets, err := signalcli.ReadSecrets(m.signalDir, cl.Account().Number)
	if err != nil {
		return nil, token, nil, err
	}
	msg, err := provisionMessage(secrets)
	if err != nil {
		return nil, token, nil, err
	}
	client, err := signalserver.NewClient(m.serverURL, m.http, secrets.ACI, secrets.DeviceID, secrets.Password)
	if err != nil {
		return nil, token, nil, err
	}
	if token, err = client.NewLinkToken(ctx); signalserver.IsStatus(err, http.StatusLengthRequired) {
		return nil, token, nil, UserError{"this account already has as many linked devices as Signal allows; unlink one first"}
	} else if err != nil {
		return nil, token, nil, err
	}
	key := make([]byte, 32)
	if _, err = rand.Read(key); err != nil {
		return nil, token, nil, err
	}
	msg.ProvisioningCode, msg.EphemeralBackupKey = token.VerificationCode, key
	envelope, err := signalserver.EncryptProvisionMessage(link.PublicKey, msg.Marshal())
	if err != nil {
		return nil, token, nil, UserError{err.Error()}
	}
	if err = client.SendProvisioningMessage(ctx, link.Address, envelope); signalserver.IsStatus(err, http.StatusNotFound) {
		return nil, token, nil, UserError{"that device link has expired: have the device show a new QR code"}
	} else if err != nil {
		return nil, token, nil, err
	}
	return client, token, key, nil
}

// provisionMessage has what signal-cli's addDevice sends (AccountHelper.addDevice), as Signal-Android fills it.
func provisionMessage(s signalcli.Secrets) (*signalserver.ProvisionMessage, error) {
	switch {
	case s.DeviceID != 1:
		return nil, UserError{"only the account's primary device can link devices"}
	case s.Password == "" || len(s.ACIIdentity.Public) != 33 || len(s.ACIIdentity.Private) != 32:
		return nil, fmt.Errorf("%w: its account file has no password or identity key", signalcli.ErrSecretsUnavailable)
	case len(s.MediaRootBackupKey) != 32:
		return nil, fmt.Errorf("%w: it hasn't created a media backup key yet (it does on its first storage sync, "+
			"shortly after registering); try again in a minute", signalcli.ErrSecretsUnavailable)
	}
	aci, err := uuid.Parse(s.ACI)
	if err != nil {
		return nil, fmt.Errorf("the account's ACI: %w", err)
	}
	msg := &signalserver.ProvisionMessage{
		ACIIdentityPublic: s.ACIIdentity.Public, ACIIdentityPrivate: s.ACIIdentity.Private, ACI: aci,
		ProfileKey: s.ProfileKey, AccountEntropyPool: s.RecoveryKey, MediaRootBackupKey: s.MediaRootBackupKey,
		AuthCredentialSalt: s.AuthCredentialSalt,
	}
	// The phone number identity goes only all together, as Signal-Android sends it.
	if pni, err := uuid.Parse(s.PNI); err == nil && s.Number != "" && len(s.PNIIdentity.Public) == 33 && len(s.PNIIdentity.Private) == 32 {
		msg.HasPNI, msg.PNI, msg.Number = true, pni, s.Number
		msg.PNIIdentityPublic, msg.PNIIdentityPrivate = s.PNIIdentity.Public, s.PNIIdentity.Private
	}
	return msg, nil
}

// How long a device has to finish linking once it's been sent its keys: it does that on its own, in seconds.
const linkTimeout = 5 * time.Minute

func (m *Manager) sendHistory(cl *connector.Client, client *signalserver.Client, token signalserver.LinkToken, key []byte) {
	ctx := m.log.WithContext(context.Background())
	device, err := waitForDevice(ctx, client, token)
	if err != nil {
		m.fail(err)
		return
	}
	m.log.Info().Int("device", device.ID).Msg("Device linked; sending it the history")
	// signal-cli finds out about the device when it lists them, so it sends the device copies of what's sent here.
	if _, err = cl.Account().Devices(ctx); err != nil {
		m.log.Warn().Err(err).Msg("Couldn't list the devices")
	}
	if err = m.transfer(ctx, client, *device, key); err != nil {
		if tellErr := client.SetTransferArchiveError(ctx, *device, signalserver.ContinueWithoutUpload); tellErr != nil {
			m.log.Err(tellErr).Msg("Couldn't tell the device to stop waiting for its history")
		}
		m.fail(err)
		return
	}
	m.log.Info().Msg("Sent the linked device its history")
	m.update(func(s *Status) { s.State = StateDone })
}

func (m *Manager) fail(err error) {
	m.log.Err(err).Msg("Sending a linked device its history failed")
	m.update(func(s *Status) { s.State, s.Error = StateFailed, err.Error() })
}

func waitForDevice(ctx context.Context, client *signalserver.Client, token signalserver.LinkToken) (*signalserver.LinkedDevice, error) {
	deadline := time.Now().Add(linkTimeout)
	for time.Now().Before(deadline) {
		device, err := client.WaitForLinkedDevice(ctx, token.TokenIdentifier, time.Until(deadline).Truncate(time.Second)+time.Second)
		var se *signalserver.StatusError
		switch {
		case err == nil && device != nil:
			return device, nil
		case errors.As(err, &se) && se.Code == http.StatusTooManyRequests:
			time.Sleep(max(se.RetryAfter, 5*time.Second))
		case err != nil:
			zerolog.Ctx(ctx).Warn().Err(err).Msg("Waiting for the linked device failed; trying again")
			time.Sleep(5 * time.Second)
		}
	}
	return nil, errors.New("the device didn't finish linking")
}
