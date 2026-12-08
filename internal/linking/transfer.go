package linking

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/rs/zerolog"
	"go.mau.fi/util/ptr"

	"github.com/cloud-in-a-bottle/bottled-signal-client/internal/backup/backuppb"
	"github.com/cloud-in-a-bottle/bottled-signal-client/internal/exporter"
	"github.com/cloud-in-a-bottle/bottled-signal-client/internal/signalserver"
)

const (
	// How long attachments are uploaded for, newest first; older ones are left out of the history (shown as
	// unavailable). A linking Android device waits an hour for its history, and Signal rate-limits uploads: after
	// the first 50 files and the first GB, to about one file a second and 1 MB/s.
	attachmentBudget = 20 * time.Minute
	uploadWorkers    = 4
	// How long uploading the archive may wait for the rate limits that the attachments ran into.
	archiveFormWait = 15 * time.Minute
)

// transfer uploads the attachments and the history archive, and tells the device where it is.
func (m *Manager) transfer(ctx context.Context, client *signalserver.Client, device signalserver.LinkedDevice, key []byte) error {
	dir, err := os.MkdirTemp(m.dir, "link-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	uploaded, err := m.uploadAttachments(ctx, client, dir)
	if err != nil {
		return err
	}

	m.update(func(s *Status) { s.State = StateArchive })
	path := filepath.Join(dir, "archive")
	counts, err := m.exports.WriteTransferArchive(ctx, path, key, uploaded, func(c exporter.Counts) {
		m.update(func(s *Status) { s.Counts = c })
	})
	m.update(func(s *Status) { s.Counts = counts })
	if err != nil {
		return fmt.Errorf("writing the history: %w", err)
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	digest := sha256.New()
	size, err := io.Copy(digest, f)
	if err != nil {
		return err
	}
	formCtx, cancel := context.WithTimeout(ctx, archiveFormWait)
	defer cancel()
	form, err := uploadForm(formCtx, client, size)
	if err != nil {
		return fmt.Errorf("uploading the history: %w", err)
	}
	if err = client.Upload(ctx, form, f, size, digest.Sum(nil)); err != nil {
		return fmt.Errorf("uploading the history: %w", err)
	}
	return client.SetTransferArchive(ctx, device, form.CDN, form.Key)
}

// uploadAttachments uploads the attachments' files, newest first, for as long as attachmentBudget allows. It returns
// the locators of those uploaded, by SHA-256; one that fails to upload is left out.
func (m *Manager) uploadAttachments(ctx context.Context, client *signalserver.Client, dir string) (map[string]*backuppb.FilePointer_LocatorInfo, error) {
	files, err := m.exports.AttachmentFiles(ctx)
	if err != nil {
		return nil, fmt.Errorf("listing the attachments: %w", err)
	}
	m.update(func(s *Status) { s.State, s.AttachmentsTotal = StateAttachments, len(files) })
	ctx, cancel := context.WithTimeout(ctx, attachmentBudget)
	defer cancel()

	var mu sync.Mutex
	uploaded := make(map[string]*backuppb.FilePointer_LocatorInfo)
	jobs := make(chan exporter.AttachmentFile)
	var wg sync.WaitGroup
	for range uploadWorkers {
		wg.Go(func() {
			for f := range jobs {
				loc, err := uploadAttachment(ctx, client, dir, f)
				if ctx.Err() != nil {
					return
				} else if err != nil {
					zerolog.Ctx(ctx).Warn().Err(err).Msg("Leaving out an attachment that couldn't be uploaded")
					continue
				}
				mu.Lock()
				uploaded[f.SHA256] = loc
				mu.Unlock()
				m.update(func(s *Status) { s.AttachmentsUploaded++ })
			}
		})
	}
feed:
	for _, f := range files {
		select {
		case jobs <- f:
		case <-ctx.Done():
			break feed
		}
	}
	close(jobs)
	wg.Wait()
	if len(uploaded) < len(files) {
		zerolog.Ctx(ctx).Info().Int("uploaded", len(uploaded)).Int("attachments", len(files)).
			Msg("Not every attachment was uploaded; the rest are unavailable on the linked device")
	}
	return uploaded, nil
}

func uploadAttachment(ctx context.Context, client *signalserver.Client, dir string, f exporter.AttachmentFile) (*backuppb.FilePointer_LocatorInfo, error) {
	if f.Size > math.MaxUint32 {
		return nil, errors.New("too large")
	}
	src, err := os.Open(f.Path)
	if err != nil {
		return nil, err
	}
	defer src.Close()
	tmp, err := os.CreateTemp(dir, "attachment-")
	if err != nil {
		return nil, err
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()
	enc, err := signalserver.EncryptAttachment(tmp, src, f.Size)
	if err != nil {
		return nil, err
	}
	form, err := uploadForm(ctx, client, enc.Size)
	if err != nil {
		return nil, err
	}
	if err = client.Upload(ctx, form, tmp, enc.Size, enc.Digest); err != nil {
		return nil, err
	}
	return &backuppb.FilePointer_LocatorInfo{
		Key:                        enc.Key,
		IntegrityCheck:             &backuppb.FilePointer_LocatorInfo_EncryptedDigest{EncryptedDigest: enc.Digest},
		Size:                       uint32(f.Size),
		TransitCdnKey:              ptr.Ptr(form.Key),
		TransitCdnNumber:           ptr.Ptr(uint32(form.CDN)),
		TransitTierUploadTimestamp: ptr.Ptr(uint64(time.Now().UnixMilli())),
	}, nil
}

// uploadForm gets an upload form, waiting out rate limits until ctx is done.
func uploadForm(ctx context.Context, client *signalserver.Client, size int64) (signalserver.UploadForm, error) {
	for {
		form, err := client.NewUploadForm(ctx, size)
		var se *signalserver.StatusError
		if !errors.As(err, &se) || se.Code != http.StatusTooManyRequests {
			return form, err
		}
		select {
		case <-time.After(max(se.RetryAfter, time.Second)):
		case <-ctx.Done():
			return form, fmt.Errorf("%w (waiting for Signal's upload rate limit)", ctx.Err())
		}
	}
}
