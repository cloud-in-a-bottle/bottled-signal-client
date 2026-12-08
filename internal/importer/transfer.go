package importer

import (
	"context"
	"io"
	"net/http"
	"os"

	"github.com/cloud-in-a-bottle/bottled-signal-client/internal/backup"
	"github.com/cloud-in-a-bottle/bottled-signal-client/internal/backup/backuppb"
	"github.com/cloud-in-a-bottle/bottled-signal-client/internal/signalserver"
)

// CDN fetches files from Signal's CDN (signalserver.Client does).
type CDN interface {
	Download(ctx context.Context, cdn int, key string, w io.Writer) error
}

// ImportTransfer imports the history archive a phone transferred to this server when it linked it (link and sync),
// decrypted with the key it sent then, downloading the attachments in it from Signal's CDN into dir as it goes. It
// shows in the import's status as an uploaded backup's import does, and returns once done.
func (m *Manager) ImportTransfer(ctx context.Context, archivePath string, key []byte, cdn CDN, dir string) (Counts, error) {
	m.mu.Lock()
	switch m.status.State {
	case StateUploading, StateReady, StateImporting:
		m.mu.Unlock()
		return Counts{}, ErrBusy
	}
	if m.svc.CurrentLogin(ctx) == nil {
		m.mu.Unlock()
		return Counts{}, ErrNotLoggedIn
	}
	m.setLocked(Status{State: StateImporting})
	m.mu.Unlock()

	r := &run{m: m, progress: m.showProgress}
	err := r.importTransfer(ctx, archivePath, key, &cdnFiles{ctx: ctx, cdn: cdn, dir: dir})
	m.mu.Lock()
	defer m.mu.Unlock()
	s := Status{State: StateDone, Progress: 1, Counts: r.counts}
	if err != nil {
		m.log.Err(err).Msg("Importing the transferred history failed")
		s = Status{State: StateFailed, Error: err.Error(), Counts: r.counts}
	} else {
		m.log.Info().Interface("counts", r.counts).Msg("Imported the transferred history")
	}
	m.setLocked(s)
	return r.counts, err
}

// cdnFiles downloads a transfer archive's attachments from Signal's CDN, and decrypts them.
type cdnFiles struct {
	ctx context.Context
	cdn CDN
	dir string
}

func (c *cdnFiles) WriteAttachment(p *backuppb.FilePointer, w io.Writer) (bool, error) {
	number, key, ok := backup.TransitFile(p)
	if !ok {
		// The phone didn't upload it (eg it ran out of time): it's missing here, as on the phone's other devices.
		return false, nil
	}
	tmp, err := os.CreateTemp(c.dir, "attachment-")
	if err != nil {
		return false, err
	}
	defer os.Remove(tmp.Name())
	err = c.cdn.Download(c.ctx, number, key, tmp)
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if signalserver.IsStatus(err, http.StatusNotFound) {
		// No longer on the CDN.
		return false, nil
	} else if err != nil {
		return false, err
	}
	return true, backup.DecryptTransitFile(p, tmp.Name(), w)
}
