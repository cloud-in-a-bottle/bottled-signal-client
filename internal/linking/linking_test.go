package linking

import (
	"bytes"
	"encoding/base64"
	"errors"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"github.com/rs/zerolog"
	"golang.org/x/crypto/curve25519"
	"google.golang.org/protobuf/encoding/protowire"

	"github.com/cloud-in-a-bottle/bottled-signal-client/internal/backup"
	"github.com/cloud-in-a-bottle/bottled-signal-client/internal/backup/backuppb"
	"github.com/cloud-in-a-bottle/bottled-signal-client/internal/exporter"
	"github.com/cloud-in-a-bottle/bottled-signal-client/internal/importer"
	"github.com/cloud-in-a-bottle/bottled-signal-client/internal/signalserver"
	"github.com/cloud-in-a-bottle/bottled-signal-client/internal/signaltest"
)

func importSample(t *testing.T, h *signaltest.Harness) importer.Counts {
	t.Helper()
	m, err := importer.NewManager(t.TempDir(), h.Dir, h.Svc, h.Store, h.Files, h.Broker, zerolog.New(zerolog.NewTestWriter(t)))
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(signaltest.SampleBackup(t))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	info, _ := f.Stat()
	if err = m.Start(info.Size()); err != nil {
		t.Fatal(err)
	}
	if err = m.Append(0, f); err != nil {
		t.Fatal(err)
	}
	if err = m.Run(h.Ctx, signaltest.RecoveryKey); err != nil {
		t.Fatal(err)
	}
	h.Eventually("the import", func() bool { return m.Status().State == importer.StateDone || m.Status().State == importer.StateFailed })
	if s := m.Status(); s.State != importer.StateDone {
		t.Fatalf("import: %+v", s)
	}
	return m.Status().Counts
}

func newManager(t *testing.T, h *signaltest.Harness, srv *signaltest.Server) *Manager {
	t.Helper()
	log := zerolog.New(zerolog.NewTestWriter(t))
	exports, err := exporter.NewManager(filepath.Join(t.TempDir(), "exports"), h.SignalDir, h.Svc, h.Store, h.Files, h.Broker, log)
	if err != nil {
		t.Fatal(err)
	}
	m, err := NewManager(filepath.Join(t.TempDir(), "links"), h.SignalDir, srv.URL(), srv.Client(), h.Svc, exports, h.Broker, log)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// deviceLink is the link a new device shows, and its provisioning private key.
func deviceLink(capabilities string) (string, []byte) {
	private := bytes.Repeat([]byte{42}, 32)
	public, _ := curve25519.X25519(private, curve25519.Basepoint)
	key := base64.StdEncoding.EncodeToString(append([]byte{5}, public...))
	return "sgnl://linkdevice?uuid=the-address&pub_key=" + url.QueryEscape(key) + "&capabilities=" + capabilities, private
}

func waitUntilFinished(t *testing.T, h *signaltest.Harness, m *Manager) Status {
	t.Helper()
	h.Eventually("the linked device's history", func() bool { return !m.Status().busy() })
	return m.Status()
}

func TestLinkAndSync(t *testing.T) {
	h := signaltest.New(t)
	h.WriteAccountFiles()
	imported := importSample(t, h)
	srv := signaltest.NewServer(t)
	m := newManager(t, h, srv)

	link, private := deviceLink("nopni2,backup5")
	if err := m.Link(h.Ctx, link); err != nil {
		t.Fatal(err)
	}
	status := waitUntilFinished(t, h, m)
	if status.State != StateDone || status.Counts.Messages != imported.Messages || status.Counts.Attachments != 1 ||
		status.AttachmentsUploaded != 1 || status.AttachmentsTotal != 1 {
		t.Fatalf("status: %+v (imported %+v)", status, imported)
	}
	if calls := h.Daemon.Calls("addDevice"); len(calls) != 0 {
		t.Fatal("signal-cli linked the device too")
	}
	if calls := h.Daemon.Calls("listDevices"); len(calls) == 0 {
		t.Fatal("signal-cli wasn't told about the device")
	}

	// The device gets the account's keys, and the key for its history.
	msg := signaltest.DecryptProvisionEnvelope(t, private, srv.Envelope("the-address"))
	for num, want := range map[int]string{
		1: string(signaltest.ACIIdentityPublic), 3: signaltest.SelfNumber, 4: "the-code", 6: string(signaltest.ProfileKey),
		8: signaltest.SelfACI, 10: signaltest.SelfPNI, 15: signaltest.RecoveryKey, 16: string(signaltest.MediaRootBackupKey),
	} {
		if got := string(msg[protowire.Number(num)]); got != want {
			t.Errorf("provisioning field %d: %q, want %q", num, got, want)
		}
	}
	key := msg[14]
	if len(key) != 32 {
		t.Fatalf("ephemeral backup key: %x", key)
	}

	transfers := srv.Transfers()
	if len(transfers) != 1 || transfers[0].DestinationDeviceID != signaltest.LinkedDeviceID ||
		transfers[0].DestinationDeviceRegistrationID != signaltest.LinkedDeviceRegistrationID ||
		transfers[0].TransferArchive.CDN != 3 || transfers[0].TransferArchive.Error != "" {
		t.Fatalf("transfer archive requests: %+v", transfers)
	}
	path := filepath.Join(t.TempDir(), "archive")
	if err := os.WriteFile(path, srv.Upload(transfers[0].TransferArchive.Key), 0o600); err != nil {
		t.Fatal(err)
	}
	r, err := backup.OpenTransferArchive(path, key, uuid.MustParse(signaltest.SelfACI))
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	var photo *backuppb.FilePointer
	items := 0
	for {
		f, err := r.Next()
		if errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			t.Fatal(err)
		}
		if item := f.GetChatItem(); item != nil {
			items++
			if as := item.GetStandardMessage().GetAttachments(); len(as) > 0 {
				photo = as[0].GetPointer()
			}
		}
	}
	if items != imported.Messages || photo == nil {
		t.Fatalf("%d items, photo %v", items, photo)
	}
	// The device downloads the photo from the CDN.
	loc := photo.GetLocatorInfo()
	if loc.GetTransitCdnNumber() != 3 || loc.GetLocalKey() != nil {
		t.Fatalf("photo locator: %v", loc)
	}
	data := signaltest.DecryptAttachment(t, srv.Upload(loc.GetTransitCdnKey()), loc.GetKey(), loc.GetEncryptedDigest(), int(loc.GetSize()))
	if string(data) != "a photo" {
		t.Fatalf("photo: %q", data)
	}
}

func TestLinkWithoutHistory(t *testing.T) {
	h := signaltest.New(t)
	srv := signaltest.NewServer(t)
	m := newManager(t, h, srv)
	link, _ := deviceLink("nopni2")
	if err := m.Link(h.Ctx, link); err != nil {
		t.Fatal(err)
	}
	if len(h.Daemon.Calls("addDevice")) != 1 || srv.Envelope("the-address") != nil || m.Status().State != StateIdle {
		t.Fatal("a device that can't take history isn't linked by signal-cli")
	}
}

func TestLinkFailureLetsTheDeviceStartWithoutHistory(t *testing.T) {
	h := signaltest.New(t)
	h.WriteAccountFiles()
	importSample(t, h)
	srv := signaltest.NewServer(t)
	srv.FailUploads = true
	m := newManager(t, h, srv)
	link, _ := deviceLink("backup5")
	if err := m.Link(h.Ctx, link); err != nil {
		t.Fatal(err)
	}
	if status := waitUntilFinished(t, h, m); status.State != StateFailed || status.Error == "" {
		t.Fatalf("status: %+v", status)
	}
	transfers := srv.Transfers()
	if len(transfers) != 1 || transfers[0].TransferArchive.Error != string(signalserver.ContinueWithoutUpload) {
		t.Fatalf("transfer archive requests: %+v", transfers)
	}
}

func TestLinkRefusals(t *testing.T) {
	h := signaltest.New(t)
	srv := signaltest.NewServer(t)
	m := newManager(t, h, srv)
	var userErr UserError
	if err := m.Link(h.Ctx, "sgnl://linkdevice?uuid=x"); !errors.As(err, &userErr) {
		t.Fatalf("an incomplete link: %v", err)
	}
	// Without signal-cli's account files there are no keys to link with.
	link, _ := deviceLink("backup5")
	if err := m.Link(h.Ctx, link); err == nil || m.Status().State != StateIdle {
		t.Fatalf("linking without the keys: %v, %+v", err, m.Status())
	}
}

// Only the primary device links devices; a linked server leaves it to the phone.
func TestLinkedServerDoesntLinkDevices(t *testing.T) {
	h := signaltest.NewLinked(t)
	m := newManager(t, h, signaltest.NewServer(t))
	for _, capabilities := range []string{"", "backup5"} {
		uri, _ := deviceLink(capabilities)
		if err := m.Link(h.Ctx, uri); !errors.Is(err, ErrLinked) {
			t.Fatalf("linking a device (capabilities %q) from a linked server: %v", capabilities, err)
		}
	}
	if calls := h.Daemon.Calls("addDevice"); len(calls) != 0 {
		t.Fatalf("addDevice calls: %d", len(calls))
	}
}
