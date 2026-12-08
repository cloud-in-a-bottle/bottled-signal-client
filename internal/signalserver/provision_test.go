package signalserver

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"io"
	"net/url"
	"testing"

	"golang.org/x/crypto/curve25519"
	"golang.org/x/crypto/hkdf"
	"google.golang.org/protobuf/encoding/protowire"
)

func mustHex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// libsignal's rust/provisioning known answers.
func TestProvisioningMatchesLibsignalVectors(t *testing.T) {
	vectors := []struct{ recipientPublic, ephemeralPrivate, iv, plaintext, envelope string }{
		{
			"0507a37cbc142093c8b755dc1b10e86cb426374ad16aa853ed0bdfc0b2b86d1c7c",
			"2022232425262728292a2b2c2d2e2f303132333435363738393a3b3c3d3e3f40",
			"4142434445464748494a4b4c4d4e4f50", "",
			"0a21055869aff450549732cbaaed5e5df9b30a6da31cb0e5742bad5ad4a1a768f1a67b1241014142434445464748494a4b4c4d4e4f50dd38a8a5dc4f1bef76ba16640e1af03fadd0202188069af3e097e01072ed07b5758219e93cd460e0587565fa2514e798",
		},
		{
			"05ab9f2628c325c141e9fb2430f106850f62930bc3f0b12df39a9b84a49c7c1d12",
			"20232425262728292a2b2c2d2e2f303132333435363738393a3b3c3d3e3f4041",
			"42434445464748494a4b4c4d4e4f5051", "hello, world!!!",
			"0a210586c15a1119201d2a9a6023aceeaf49664a54186ad2db465845331707b6da2b0d12410142434445464748494a4b4c4d4e4f5051e761cf0561eaccc5957d1cd34336ccbcdc3738d8c472d2d1b8f094c163d954c5838fa697e9cd42ae48df90e130c73d7d",
		},
	}
	for _, v := range vectors {
		var key [33]byte
		copy(key[:], mustHex(t, v.recipientPublic))
		got, err := encryptProvisionMessage(mustHex(t, v.ephemeralPrivate), mustHex(t, v.iv), key, []byte(v.plaintext))
		if err != nil {
			t.Fatal(err)
		}
		if hex.EncodeToString(got) != v.envelope {
			t.Fatalf("envelope for %q:\n%x\nwant\n%s", v.plaintext, got, v.envelope)
		}
	}
}

// DecryptProvisionEnvelope is what the new device does, for tests that play it.
func DecryptProvisionEnvelope(t *testing.T, private, envelope []byte) []byte {
	t.Helper()
	var public, body []byte
	for b := envelope; len(b) > 0; {
		num, typ, n := protowire.ConsumeTag(b)
		b = b[n:]
		v, n := protowire.ConsumeBytes(b)
		if typ != protowire.BytesType || n < 0 {
			t.Fatal("bad envelope")
		}
		b = b[n:]
		switch num {
		case 1:
			public = v
		case 2:
			body = v
		}
	}
	shared, err := curve25519.X25519(private, public[1:])
	if err != nil {
		t.Fatal(err)
	}
	keys := make([]byte, 64)
	_, _ = io.ReadFull(hkdf.New(sha256.New, shared, nil, []byte("TextSecure Provisioning Message")), keys)
	mac := hmac.New(sha256.New, keys[32:])
	mac.Write(body[:len(body)-32])
	if body[0] != 1 || !hmac.Equal(mac.Sum(nil), body[len(body)-32:]) {
		t.Fatal("bad envelope MAC")
	}
	block, _ := aes.NewCipher(keys[:32])
	pt := bytes.Clone(body[17 : len(body)-32])
	cipher.NewCBCDecrypter(block, body[1:17]).CryptBlocks(pt, pt)
	return pt[:len(pt)-int(pt[len(pt)-1])]
}

func TestProvisionRoundTrip(t *testing.T) {
	private := bytes.Repeat([]byte{7}, 32)
	public, _ := curve25519.X25519(private, curve25519.Basepoint)
	link := "sgnl://linkdevice?uuid=abc-123&pub_key=" + url.QueryEscape(base64.StdEncoding.EncodeToString(append([]byte{5}, public...))) +
		"&capabilities=nopni2,backup5"
	d, err := ParseDeviceLink(link)
	if err != nil {
		t.Fatal(err)
	}
	if d.Address != "abc-123" || !d.LinkAndSync {
		t.Fatalf("%+v", d)
	}
	msg := (&ProvisionMessage{ProvisioningCode: "code", EphemeralBackupKey: bytes.Repeat([]byte{1}, 32)}).Marshal()
	envelope, err := EncryptProvisionMessage(d.PublicKey, msg)
	if err != nil {
		t.Fatal(err)
	}
	if got := DecryptProvisionEnvelope(t, private, envelope); !bytes.Equal(got, msg) {
		t.Fatalf("decrypted %x, want %x", got, msg)
	}
}

func TestParseDeviceLink(t *testing.T) {
	key := append([]byte{5}, bytes.Repeat([]byte{0xfb}, 32)...)
	for _, encoded := range []string{
		base64.StdEncoding.EncodeToString(key), base64.RawURLEncoding.EncodeToString(key), base64.RawStdEncoding.EncodeToString(key),
	} {
		d, err := ParseDeviceLink("sgnl://linkdevice?uuid=x&pub_key=" + url.QueryEscape(encoded))
		if err != nil || !bytes.Equal(d.PublicKey[:], key) || d.LinkAndSync {
			t.Fatalf("%s: %+v, %v", encoded, d, err)
		}
	}
	for _, bad := range []string{"https://example.com", "sgnl://linkdevice?uuid=x", "sgnl://linkdevice?pub_key=BQ", "sgnl://other?uuid=x"} {
		if _, err := ParseDeviceLink(bad); err == nil {
			t.Fatalf("accepted %s", bad)
		}
	}
}
