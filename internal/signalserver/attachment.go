package signalserver

import (
	"bufio"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"io"
	"math"
)

// EncryptedAttachment is an attachment encrypted for upload, as Signal's apps send them.
type EncryptedAttachment struct {
	// AES-256 key ‖ HMAC-SHA256 key.
	Key []byte
	// SHA-256 of the encrypted file: what the recipient checks it against.
	Digest []byte
	// Of the encrypted file.
	Size int64
}

// PaddedSize is how large an attachment's plaintext is made, with zeros, before encrypting it, so its size says less
// about it (libsignal-service's PaddingInputStream.getPaddedSize).
func PaddedSize(size int64) int64 {
	if size <= 1 {
		return 541
	}
	return max(541, int64(math.Floor(math.Pow(1.05, math.Ceil(math.Log(float64(size))/math.Log(1.05))))))
}

// EncryptAttachment writes `IV ‖ AES-256-CBC-PKCS7(plaintext ‖ zero padding) ‖ HMAC-SHA256(IV ‖ ciphertext)` of the
// size bytes src holds to dst, with a new random key (libsignal-service's AttachmentCipherOutputStream).
func EncryptAttachment(dst io.Writer, src io.Reader, size int64) (EncryptedAttachment, error) {
	key := make([]byte, 64)
	iv := make([]byte, aes.BlockSize)
	if _, err := rand.Read(key); err != nil {
		return EncryptedAttachment{}, err
	}
	if _, err := rand.Read(iv); err != nil {
		return EncryptedAttachment{}, err
	}
	block, err := aes.NewCipher(key[:32])
	if err != nil {
		return EncryptedAttachment{}, err
	}
	digest := sha256.New()
	counted := &countingWriter{w: io.MultiWriter(dst, digest)}
	mac := hmac.New(sha256.New, key[32:])
	out := io.MultiWriter(counted, mac)
	if _, err = out.Write(iv); err != nil {
		return EncryptedAttachment{}, err
	}
	enc := &cbcEncrypter{mode: cipher.NewCBCEncrypter(block, iv), out: bufio.NewWriterSize(out, 1<<20)}
	n, err := io.Copy(enc, src)
	if err != nil {
		return EncryptedAttachment{}, err
	} else if n != size {
		return EncryptedAttachment{}, errors.New("the attachment's file isn't the size it should be")
	}
	if _, err = enc.Write(make([]byte, PaddedSize(size)-size)); err != nil {
		return EncryptedAttachment{}, err
	}
	if err = enc.close(); err != nil {
		return EncryptedAttachment{}, err
	}
	// The MAC goes in the file (and its digest) but isn't MACed itself.
	if _, err = counted.Write(mac.Sum(nil)); err != nil {
		return EncryptedAttachment{}, err
	}
	return EncryptedAttachment{Key: key, Digest: digest.Sum(nil), Size: counted.n}, nil
}

type countingWriter struct {
	w io.Writer
	n int64
}

func (c *countingWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}

// cbcEncrypter encrypts whole blocks as they come, and pads the rest on close.
type cbcEncrypter struct {
	mode    cipher.BlockMode
	out     *bufio.Writer
	pending []byte
}

func (c *cbcEncrypter) Write(p []byte) (int, error) {
	c.pending = append(c.pending, p...)
	full := len(c.pending) - len(c.pending)%aes.BlockSize
	if full > 0 {
		ct := make([]byte, full)
		c.mode.CryptBlocks(ct, c.pending[:full])
		c.pending = append(c.pending[:0], c.pending[full:]...)
		if _, err := c.out.Write(ct); err != nil {
			return 0, err
		}
	}
	return len(p), nil
}

func (c *cbcEncrypter) close() error {
	pad := aes.BlockSize - len(c.pending)
	for range pad {
		c.pending = append(c.pending, byte(pad))
	}
	c.mode.CryptBlocks(c.pending, c.pending)
	if _, err := c.out.Write(c.pending); err != nil {
		return err
	}
	return c.out.Flush()
}
