package signalserver

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/sha256"
	"testing"
)

func TestPaddedSize(t *testing.T) {
	// Computed with libsignal-service's formula, in Java's doubles.
	for size, want := range map[int64]int64{0: 541, 1: 541, 541: 541, 542: 568, 1000: 1020, 1 << 20: 1093831} {
		if got := PaddedSize(size); got != want {
			t.Errorf("PaddedSize(%d) = %d, want %d", size, got, want)
		}
	}
}

func TestEncryptAttachment(t *testing.T) {
	plain := bytes.Repeat([]byte("attachment "), 300)
	var out bytes.Buffer
	enc, err := EncryptAttachment(&out, bytes.NewReader(plain), int64(len(plain)))
	if err != nil {
		t.Fatal(err)
	}
	file := out.Bytes()
	if int64(len(file)) != enc.Size {
		t.Fatalf("size %d, file %d", enc.Size, len(file))
	}
	if digest := sha256.Sum256(file); !bytes.Equal(digest[:], enc.Digest) {
		t.Fatal("digest isn't the file's")
	}
	mac := hmac.New(sha256.New, enc.Key[32:])
	mac.Write(file[:len(file)-32])
	if !hmac.Equal(mac.Sum(nil), file[len(file)-32:]) {
		t.Fatal("bad MAC")
	}
	block, _ := aes.NewCipher(enc.Key[:32])
	pt := bytes.Clone(file[16 : len(file)-32])
	cipher.NewCBCDecrypter(block, file[:16]).CryptBlocks(pt, pt)
	pt = pt[:len(pt)-int(pt[len(pt)-1])]
	if int64(len(pt)) != PaddedSize(int64(len(plain))) || !bytes.Equal(pt[:len(plain)], plain) ||
		!bytes.Equal(pt[len(plain):], make([]byte, len(pt)-len(plain))) {
		t.Fatal("decrypted attachment differs")
	}

	if _, err = EncryptAttachment(&out, bytes.NewReader(plain), int64(len(plain))+1); err == nil {
		t.Fatal("accepted a file of the wrong size")
	}
}
