package history

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/rs/zerolog"
	"google.golang.org/protobuf/encoding/protowire"

	"github.com/cloud-in-a-bottle/bottled-bridge-core/store"

	"github.com/cloud-in-a-bottle/bottled-signal-client/internal/exporter"
	"github.com/cloud-in-a-bottle/bottled-signal-client/internal/importer"
	"github.com/cloud-in-a-bottle/bottled-signal-client/internal/linking"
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

func newManager(t *testing.T, h *signaltest.Harness, srv *signaltest.Server) (*Manager, *importer.Manager) {
	t.Helper()
	log := zerolog.New(zerolog.NewTestWriter(t))
	imports, err := importer.NewManager(t.TempDir(), h.Dir, h.Svc, h.Store, h.Files, h.Broker, log)
	if err != nil {
		t.Fatal(err)
	}
	m, err := NewManager(filepath.Join(t.TempDir(), "history"), h.SignalDir, srv.URL(), srv.Client(), imports, h.Broker, log)
	if err != nil {
		t.Fatal(err)
	}
	return m, imports
}

func waitUntilFinished(t *testing.T, h *signaltest.Harness, m *Manager) Status {
	t.Helper()
	h.Eventually("the history", func() bool {
		s := m.Status().State
		return s == StateDone || s == StateFailed || s == StateSkipped
	})
	return m.Status()
}

// A server that's the primary device sends its history to a newly linked device (with the linking package), and a
// server that's the linked device receives it: everything that was imported on one arrives on the other.
// sendFromPrimary has a server that's the primary device, with the sample backup imported, link a device with link
// and sync (with the linking package) and send it its history, through srv. It returns what it imported, and the key it
// sent the device.
func sendFromPrimary(t *testing.T, srv *signaltest.Server) (*signaltest.Harness, importer.Counts, []byte) {
	t.Helper()
	primary := signaltest.New(t)
	primary.WriteAccountFiles()
	sent := importSample(t, primary)
	exports, err := exporter.NewManager(filepath.Join(t.TempDir(), "exports"), primary.SignalDir, primary.Svc, primary.Store, primary.Files, primary.Broker, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	links, err := linking.NewManager(filepath.Join(t.TempDir(), "links"), primary.SignalDir, srv.URL(), srv.Client(), primary.Svc, exports, primary.Broker, zerolog.Nop())
	if err != nil {
		t.Fatal(err)
	}
	link, private := signaltest.DeviceLink("backup5")
	if err = links.Link(primary.Ctx, link); err != nil {
		t.Fatal(err)
	}
	primary.Eventually("the history sent", func() bool { return len(srv.Transfers()) == 1 })
	return primary, sent, signaltest.DecryptProvisionEnvelope(t, private, srv.Envelope("the-address"))[protowire.Number(14)]
}

// A server that's the primary device sends its history to a newly linked device, and a server that's the linked device
// receives it: everything that was imported on one arrives on the other.
func TestReceivesWhatAPrimarySends(t *testing.T) {
	srv := signaltest.NewServer(t)
	linked := signaltest.NewLinked(t)
	m, _ := newManager(t, linked, srv)
	primary, sent, key := sendFromPrimary(t, srv)
	m.Receive(signaltest.SelfNumber, key)

	status := waitUntilFinished(t, linked, m)
	if status.State != StateDone || status.Counts.Messages != sent.Messages || status.Counts.Attachments != 1 {
		t.Fatalf("status: %+v (sent %+v)", status, sent)
	}
	// The archive has the messages (not update notices, which backups for another device leave out), with their
	// attachments, downloaded from the CDN.
	messages := func(h *signaltest.Harness) []store.Message {
		var out []store.Message
		for _, m := range h.Messages(signaltest.DMKey(signaltest.AliceACI)) {
			if m.Kind == "message" {
				out = append(out, m)
			}
		}
		return out
	}
	want, got := messages(primary), messages(linked)
	if len(got) == 0 || len(got) != len(want) {
		t.Fatalf("messages with Alice: %d here, %d on the primary", len(got), len(want))
	}
	attachments := 0
	for i := range want {
		g, w := got[i], want[i]
		if g.Body != w.Body || g.SentAt != w.SentAt || g.Outgoing != w.Outgoing || len(g.Attachments) != len(w.Attachments) {
			t.Errorf("message %d: %+v, want %+v", i, g, w)
			continue
		}
		for j := range w.Attachments {
			if g.Attachments[j].Status != w.Attachments[j].Status || g.Attachments[j].Filename != w.Attachments[j].Filename {
				t.Errorf("message %d's attachment: %+v, want %+v", i, g.Attachments[j], w.Attachments[j])
			}
			if g.Attachments[j].Status == "present" {
				attachments++
			}
		}
	}
	if attachments != 1 {
		t.Fatalf("%d attachments arrived", attachments)
	}
}

// An attachment that's gone from the CDN (it keeps them a few weeks) is missing here, like one the phone didn't upload.
func TestAttachmentGoneFromTheCDN(t *testing.T) {
	srv := signaltest.NewServer(t)
	linked := signaltest.NewLinked(t)
	m, _ := newManager(t, linked, srv)
	_, sent, key := sendFromPrimary(t, srv)
	archive := srv.Transfers()[0].TransferArchive.Key
	for _, k := range srv.UploadKeys() {
		if k != archive {
			srv.DeleteFile(k)
		}
	}
	m.Receive(signaltest.SelfNumber, key)
	if s := waitUntilFinished(t, linked, m); s.State != StateDone || s.Counts.Messages != sent.Messages || s.Counts.Attachments != 0 {
		t.Fatalf("status: %+v (sent %+v)", s, sent)
	}
}

func TestPhoneSendsNoHistory(t *testing.T) {
	srv := signaltest.NewServer(t)
	linked := signaltest.NewLinked(t)
	m, _ := newManager(t, linked, srv)
	m.Receive(signaltest.SelfNumber, make([]byte, 32))
	srv.SendTransferArchive(0, "", "CONTINUE_WITHOUT_UPLOAD")
	if s := waitUntilFinished(t, linked, m); s.State != StateSkipped || s.Error != "your phone didn't send the history" {
		t.Fatalf("status: %+v", s)
	}
}

// An archive that doesn't decrypt with the key (eg the wrong one) fails, rather than importing nothing quietly.
func TestArchiveForAnotherKey(t *testing.T) {
	srv := signaltest.NewServer(t)
	linked := signaltest.NewLinked(t)
	m, imports := newManager(t, linked, srv)
	srv.PutFile("the-archive", []byte("not an archive for this key, nor any other"))
	srv.SendTransferArchive(3, "the-archive", "")
	m.Receive(signaltest.SelfNumber, make([]byte, 32))
	if s := waitUntilFinished(t, linked, m); s.State != StateFailed {
		t.Fatalf("status: %+v", s)
	}
	if s := imports.Status(); s.State != importer.StateFailed {
		t.Fatalf("import status: %+v", s)
	}
}
