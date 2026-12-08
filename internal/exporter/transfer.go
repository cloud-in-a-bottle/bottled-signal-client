package exporter

import (
	"cmp"
	"context"
	"os"
	"slices"
	"time"

	"github.com/cloud-in-a-bottle/bottled-bridge-core/store"

	"github.com/cloud-in-a-bottle/bottled-signal-client/internal/backup"
	"github.com/cloud-in-a-bottle/bottled-signal-client/internal/backup/backuppb"
)

// AttachmentFile is the file of one or more attachments in messages.
type AttachmentFile struct {
	SHA256 string
	Path   string
	Size   int64
	// When the newest message with it was sent.
	SentAt int64
}

// AttachmentFiles lists the files of the attachments a transfer archive could have, newest first, each once.
func (m *Manager) AttachmentFiles(ctx context.Context) ([]AttachmentFile, error) {
	bySHA := make(map[string]*AttachmentFile)
	err := m.st.ExportMessages(ctx, func(msg store.ExportMessage) error {
		if msg.Kind != "message" || msg.DeletedAt != 0 {
			return nil
		}
		for _, a := range msg.Attachments {
			if a.Status != "present" || a.FileSHA256 == "" {
				continue
			}
			if f, ok := bySHA[a.FileSHA256]; ok {
				f.SentAt = max(f.SentAt, msg.SentAt)
				continue
			}
			path := m.fs.Path(a.FileSHA256)
			info, err := os.Stat(path)
			if err != nil {
				// The export leaves it out too.
				continue
			}
			bySHA[a.FileSHA256] = &AttachmentFile{SHA256: a.FileSHA256, Path: path, Size: info.Size(), SentAt: msg.SentAt}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	out := make([]AttachmentFile, 0, len(bySHA))
	for _, f := range bySHA {
		out = append(out, *f)
	}
	slices.SortFunc(out, func(a, b AttachmentFile) int {
		return cmp.Or(cmp.Compare(b.SentAt, a.SentAt), cmp.Compare(a.SHA256, b.SHA256))
	})
	return out, nil
}

// WriteTransferArchive writes everything here as the archive a newly linked device restores (see
// backup.TransferArchiveWriter), encrypted with the key it was sent while linking. Attachments are in it if their
// file is in uploaded (by SHA-256), which locates it on Signal's CDN, and unavailable otherwise. progress gets the
// counts as it goes.
func (m *Manager) WriteTransferArchive(ctx context.Context, path string, key []byte, uploaded map[string]*backuppb.FilePointer_LocatorInfo, progress func(Counts)) (Counts, error) {
	e := &export{m: m, now: time.Now(), progress: progress}
	cl, aci, info, err := e.begin(ctx)
	if err != nil {
		return Counts{}, err
	}
	w, err := backup.NewTransferArchiveWriter(path, key, aci, info)
	if err != nil {
		return Counts{}, err
	}
	// The device deletes disappearing messages on time itself, however soon that is.
	e.out, e.minExpiryLeft = w, 0
	e.attachment = func(_ context.Context, a store.ExportAttachment) (*backuppb.FilePointer_LocatorInfo, error) {
		return uploaded[a.FileSHA256], nil
	}
	if err = e.write(ctx, cl); err != nil {
		_ = w.Close()
		return e.counts, err
	}
	return e.counts, w.Close()
}
