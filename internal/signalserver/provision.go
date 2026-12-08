package signalserver

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/url"
	"slices"
	"strings"

	"golang.org/x/crypto/curve25519"
	"golang.org/x/crypto/hkdf"
	"google.golang.org/protobuf/encoding/protowire"
)

// The X25519 key type byte that starts a serialized libsignal public key.
const djbType = 0x05

// linkAndSyncCapability is in the link of a device that can restore history while linking.
const linkAndSyncCapability = "backup5"

// DeviceLink is what a new device shows as its QR code: sgnl://linkdevice?uuid=…&pub_key=…&capabilities=….
type DeviceLink struct {
	// Where the provisioning server holds the device's connection.
	Address string
	// The device's provisioning key, with its type byte.
	PublicKey [33]byte
	// The device can be sent its history while linking.
	LinkAndSync bool
}

// ParseDeviceLink reads a device link.
func ParseDeviceLink(link string) (DeviceLink, error) {
	u, err := url.Parse(strings.TrimSpace(link))
	if err != nil || u.Scheme != "sgnl" || u.Host != "linkdevice" {
		return DeviceLink{}, errors.New("that isn't a Signal device link (sgnl://linkdevice?…)")
	}
	q := u.Query()
	d := DeviceLink{Address: q.Get("uuid")}
	key, err := decodeBase64(q.Get("pub_key"))
	if d.Address == "" || err != nil || len(key) != 33 || key[0] != djbType {
		return DeviceLink{}, errors.New("that device link is incomplete or damaged")
	}
	copy(d.PublicKey[:], key)
	d.LinkAndSync = slices.Contains(strings.Split(q.Get("capabilities"), ","), linkAndSyncCapability)
	return d, nil
}

// decodeBase64 takes any of the variants apps put in links: standard or URL-safe, padded or not.
func decodeBase64(s string) ([]byte, error) {
	s = strings.TrimRight(s, "=")
	if strings.ContainsAny(s, "-_") {
		return base64.RawURLEncoding.DecodeString(s)
	}
	return base64.RawStdEncoding.DecodeString(s)
}

// ProvisionMessage is what a new device is given to become one of the account's devices (Provisioning.proto).
type ProvisionMessage struct {
	ACIIdentityPublic, ACIIdentityPrivate []byte
	// Left out, with Number and PNI, for an account without a phone number identity.
	PNIIdentityPublic, PNIIdentityPrivate []byte
	ACI, PNI                              [16]byte
	HasPNI                                bool
	Number                                string
	ProvisioningCode                      string
	ProfileKey                            []byte
	// The key the history archive is encrypted with; nil to link without history.
	EphemeralBackupKey []byte
	AccountEntropyPool string
	MediaRootBackupKey []byte
	AuthCredentialSalt []byte
}

// provisioningVersionCurrent is ProvisioningVersion.CURRENT (TABLET_SUPPORT).
const provisioningVersionCurrent = 1

// Marshal encodes the message, with its fields as Signal-Android's LinkDeviceApi fills them.
func (m *ProvisionMessage) Marshal() []byte {
	var b []byte
	putBytes := func(num protowire.Number, v []byte) {
		if v != nil {
			b = protowire.AppendTag(b, num, protowire.BytesType)
			b = protowire.AppendBytes(b, v)
		}
	}
	putString := func(num protowire.Number, v string) {
		if v != "" {
			putBytes(num, []byte(v))
		}
	}
	putVarint := func(num protowire.Number, v uint64) {
		b = protowire.AppendTag(b, num, protowire.VarintType)
		b = protowire.AppendVarint(b, v)
	}
	putBytes(1, m.ACIIdentityPublic)
	putBytes(2, m.ACIIdentityPrivate)
	if m.HasPNI {
		putString(3, m.Number)
	}
	putString(4, m.ProvisioningCode)
	putBytes(6, m.ProfileKey)
	putString(8, uuidString(m.ACI))
	putVarint(9, provisioningVersionCurrent)
	if m.HasPNI {
		putString(10, uuidString(m.PNI))
		putBytes(11, m.PNIIdentityPublic)
		putBytes(12, m.PNIIdentityPrivate)
	}
	putBytes(14, m.EphemeralBackupKey)
	putString(15, m.AccountEntropyPool)
	putBytes(16, m.MediaRootBackupKey)
	putBytes(17, m.ACI[:])
	if m.HasPNI {
		putBytes(18, m.PNI[:])
	}
	putBytes(19, m.AuthCredentialSalt)
	return b
}

func uuidString(id [16]byte) string {
	return fmt.Sprintf("%x-%x-%x-%x-%x", id[0:4], id[4:6], id[6:8], id[8:10], id[10:16])
}

// EncryptProvisionMessage encrypts a serialized ProvisionMessage to the device's provisioning key, returning a
// serialized ProvisionEnvelope (libsignal's rust/provisioning encrypt_provision_message).
func EncryptProvisionMessage(theirKey [33]byte, message []byte) ([]byte, error) {
	ephemeral := make([]byte, 32)
	iv := make([]byte, aes.BlockSize)
	if _, err := rand.Read(ephemeral); err != nil {
		return nil, err
	}
	if _, err := rand.Read(iv); err != nil {
		return nil, err
	}
	return encryptProvisionMessage(ephemeral, iv, theirKey, message)
}

func encryptProvisionMessage(ephemeral, iv []byte, theirKey [33]byte, message []byte) ([]byte, error) {
	if theirKey[0] != djbType {
		return nil, errors.New("the device's provisioning key isn't an X25519 key")
	}
	shared, err := curve25519.X25519(ephemeral, theirKey[1:])
	if err != nil {
		return nil, fmt.Errorf("the device's provisioning key is invalid: %w", err)
	}
	ourPublic, err := curve25519.X25519(ephemeral, curve25519.Basepoint)
	if err != nil {
		return nil, err
	}
	keys := make([]byte, 64)
	if _, err = io.ReadFull(hkdf.New(sha256.New, shared, nil, []byte("TextSecure Provisioning Message")), keys); err != nil {
		return nil, err
	}
	encKey, macKey := keys[:32], keys[32:]
	block, err := aes.NewCipher(encKey)
	if err != nil {
		return nil, err
	}
	pad := aes.BlockSize - len(message)%aes.BlockSize
	ct := append(slices.Clone(message), bytes.Repeat([]byte{byte(pad)}, pad)...)
	cipher.NewCBCEncrypter(block, iv).CryptBlocks(ct, ct)
	// The body is version ‖ IV ‖ ciphertext ‖ HMAC over all of those.
	body := append([]byte{1}, iv...)
	body = append(body, ct...)
	mac := hmac.New(sha256.New, macKey)
	mac.Write(body)
	body = mac.Sum(body)

	var envelope []byte
	envelope = protowire.AppendTag(envelope, 1, protowire.BytesType)
	envelope = protowire.AppendBytes(envelope, append([]byte{djbType}, ourPublic...))
	envelope = protowire.AppendTag(envelope, 2, protowire.BytesType)
	envelope = protowire.AppendBytes(envelope, body)
	return envelope, nil
}
