package backup

import (
	"bytes"
	"errors"
	"io"
	"path/filepath"
	"testing"

	"github.com/cloud-in-a-bottle/bottled-signal-client/internal/backup/backuppb"
)

func TestTransferArchiveRoundTrip(t *testing.T) {
	key := bytes.Repeat([]byte{9}, 32)
	aci := [16]byte{1, 2, 3}
	path := filepath.Join(t.TempDir(), "archive")
	w, err := NewTransferArchiveWriter(path, key, aci, &backuppb.BackupInfo{Version: 1, BackupTimeMs: 1234})
	if err != nil {
		t.Fatal(err)
	}
	if err = w.WriteFrame(&backuppb.Frame{Item: &backuppb.Frame_Account{Account: &backuppb.AccountData{GivenName: "Me"}}}); err != nil {
		t.Fatal(err)
	}
	if err = w.Close(); err != nil {
		t.Fatal(err)
	}

	r, err := OpenTransferArchive(path, key, aci, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if r.Info().GetBackupTimeMs() != 1234 {
		t.Fatalf("info: %v", r.Info())
	}
	f, err := r.Next()
	if err != nil || f.GetAccount().GetGivenName() != "Me" {
		t.Fatalf("frame: %v, %v", f, err)
	}
	if _, err = r.Next(); !errors.Is(err, io.EOF) {
		t.Fatalf("after the last frame: %v", err)
	}

	// The backup ID comes from the ACI, so another account's device can't read it, nor can another key.
	if _, err = OpenTransferArchive(path, key, [16]byte{4}, nil); err == nil {
		t.Fatal("opened with another ACI")
	}
	if _, err = OpenTransferArchive(path, bytes.Repeat([]byte{8}, 32), aci, nil); err == nil {
		t.Fatal("opened with another key")
	}
}
