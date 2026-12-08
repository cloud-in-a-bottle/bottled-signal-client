package backup

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/cloud-in-a-bottle/bottled-signal-client/internal/backup/backuppb"
)

// TransitFile is where a transfer archive's attachment is on Signal's CDN (its transit tier), or ok is false if the
// pointer has none (the primary device didn't upload it).
func TransitFile(p *backuppb.FilePointer) (cdn int, key string, ok bool) {
	loc := p.GetLocatorInfo()
	if loc.GetTransitCdnKey() == "" || len(loc.GetKey()) == 0 {
		return 0, "", false
	}
	return int(loc.GetTransitCdnNumber()), loc.GetTransitCdnKey(), true
}

// DecryptTransitFile decrypts an attachment downloaded from Signal's CDN to path (see TransitFile) into w, checking
// it against the pointer's digest of the encrypted file or hash of the plaintext.
func DecryptTransitFile(p *backuppb.FilePointer, path string, w io.Writer) error {
	loc := p.GetLocatorInfo()
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	open := func() (io.ReadCloser, error) { return os.Open(path) }
	var plaintextHash []byte
	switch check := loc.GetIntegrityCheck().(type) {
	case *backuppb.FilePointer_LocatorInfo_EncryptedDigest:
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		digest := sha256.New()
		_, err = io.Copy(digest, f)
		_ = f.Close()
		if err != nil {
			return err
		}
		if string(digest.Sum(nil)) != string(check.EncryptedDigest) {
			return errors.New("attachment doesn't match its digest")
		}
	case *backuppb.FilePointer_LocatorInfo_PlaintextHash:
		plaintextHash = check.PlaintextHash
	default:
		return errors.New("attachment has no digest or hash to check it against")
	}
	if err = decryptAttachment(open, info.Size(), loc.GetKey(), int64(loc.GetSize()), plaintextHash, w); err != nil {
		return fmt.Errorf("attachment: %w", err)
	}
	return nil
}
