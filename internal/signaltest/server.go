package signaltest

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/curve25519"
	"golang.org/x/crypto/hkdf"
	"google.golang.org/protobuf/encoding/protowire"
)

// The account's password, as WriteAccountFiles writes it.
const Password = "signal-cli's password"

// Server is a fake of Signal's API server and CDN, for linking devices: it plays the new device's side too, linking it
// (as device 2) as soon as it's sent a provisioning message. The new device can sign in too (with the account's
// password), to wait for its transfer archive and download it.
type Server struct {
	t   *testing.T
	srv *httptest.Server

	// FailUploads makes the CDN refuse every upload.
	FailUploads bool

	mu sync.Mutex
	// Provisioning envelopes sent, by provisioning address.
	Envelopes map[string][]byte
	// What was uploaded, by CDN key.
	Uploads map[string][]byte
	// The transfer archive requests the device was sent.
	TransferArchives []TransferArchiveRequest
	linked           bool
	nextKey          int
}

// TransferArchiveRequest is a PUT /v1/devices/transfer_archive.
type TransferArchiveRequest struct {
	DestinationDeviceID             int `json:"destinationDeviceId"`
	DestinationDeviceRegistrationID int `json:"destinationDeviceRegistrationId"`
	TransferArchive                 struct {
		CDN   int    `json:"cdn,omitempty"`
		Key   string `json:"key,omitempty"`
		Error string `json:"error,omitempty"`
	} `json:"transferArchive"`
}

// The linked device's ID and registration ID.
const (
	LinkedDeviceID             = 2
	LinkedDeviceRegistrationID = 4321
)

func NewServer(t *testing.T) *Server {
	s := &Server{t: t, Envelopes: map[string][]byte{}, Uploads: map[string][]byte{}}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/devices/provisioning/code", s.auth(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]string{"verificationCode": "the-code", "tokenIdentifier": "the-token"})
	}))
	mux.HandleFunc("PUT /v1/provisioning/{address}", s.auth(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Body string `json:"body"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		envelope, err := base64.StdEncoding.DecodeString(body.Body)
		if err != nil {
			http.Error(w, "bad body", http.StatusUnprocessableEntity)
			return
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		s.Envelopes[r.PathValue("address")] = envelope
		s.linked = true
		w.WriteHeader(http.StatusNoContent)
	}))
	mux.HandleFunc("GET /v1/devices/wait_for_linked_device/the-token", s.auth(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		if !s.linked {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		writeJSON(w, map[string]any{"id": LinkedDeviceID, "registrationId": LinkedDeviceRegistrationID, "lastSeen": 0})
	}))
	mux.HandleFunc("GET /v4/attachments/form/upload", s.auth(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.nextKey++
		key := fmt.Sprintf("cdn-key-%d", s.nextKey)
		s.mu.Unlock()
		writeJSON(w, map[string]any{
			"cdn": 3, "key": key, "signedUploadLocation": s.srv.URL + "/tus",
			"headers": map[string]string{
				"Authorization": "Basic upload-credentials", "Upload-Metadata": "filename " + base64.StdEncoding.EncodeToString([]byte(key)),
			},
		})
	}))
	mux.HandleFunc("POST /tus", s.tusUpload)
	mux.HandleFunc("GET /attachments/{key}", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		data, ok := s.Uploads[r.PathValue("key")]
		s.mu.Unlock()
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(data)
	})
	mux.HandleFunc("GET /v1/devices/transfer_archive", s.linkedAuth(s.waitForTransferArchive))
	mux.HandleFunc("PUT /v1/devices/transfer_archive", s.auth(func(w http.ResponseWriter, r *http.Request) {
		var req TransferArchiveRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "bad body", http.StatusUnprocessableEntity)
			return
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		s.TransferArchives = append(s.TransferArchives, req)
		w.WriteHeader(http.StatusNoContent)
	}))
	s.srv = httptest.NewServer(mux)
	t.Cleanup(s.srv.Close)
	return s
}

func (s *Server) URL() string {
	return s.srv.URL
}

func (s *Server) Client() *http.Client {
	return s.srv.Client()
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func (s *Server) auth(next http.HandlerFunc) http.HandlerFunc {
	return s.authAs(PrimaryDeviceID, next)
}

// linkedAuth is auth, for the linked device.
func (s *Server) linkedAuth(next http.HandlerFunc) http.HandlerFunc {
	return s.authAs(LinkedDeviceID, next)
}

func (s *Server) authAs(deviceID int, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		user, pass, ok := r.BasicAuth()
		if !ok || user != fmt.Sprintf("%s.%d", SelfACI, deviceID) || pass != Password {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next(w, r)
	}
}

// waitForTransferArchive answers the linked device with the transfer archive (or error) it was last sent, waiting a
// little for one if there's none yet.
func (s *Server) waitForTransferArchive(w http.ResponseWriter, r *http.Request) {
	deadline := time.Now().Add(time.Second)
	for {
		s.mu.Lock()
		var found *TransferArchiveRequest
		for i := range s.TransferArchives {
			if s.TransferArchives[i].DestinationDeviceID == LinkedDeviceID {
				found = &s.TransferArchives[i]
			}
		}
		s.mu.Unlock()
		if found != nil {
			writeJSON(w, found.TransferArchive)
			return
		}
		if time.Now().After(deadline) || r.Context().Err() != nil {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// SendTransferArchive tells the linked device where its archive is, or that there won't be one (with an error), as
// the primary device does.
func (s *Server) SendTransferArchive(cdn int, key, transferError string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	req := TransferArchiveRequest{DestinationDeviceID: LinkedDeviceID, DestinationDeviceRegistrationID: LinkedDeviceRegistrationID}
	req.TransferArchive.CDN, req.TransferArchive.Key, req.TransferArchive.Error = cdn, key, transferError
	s.TransferArchives = append(s.TransferArchives, req)
}

// tusUpload is TUS creation-with-upload, checking the upload credentials and checksum.
func (s *Server) tusUpload(w http.ResponseWriter, r *http.Request) {
	name, ok := strings.CutPrefix(r.Header.Get("Upload-Metadata"), "filename ")
	key, err := base64.StdEncoding.DecodeString(name)
	if !ok || err != nil || r.Header.Get("Authorization") != "Basic upload-credentials" || r.Header.Get("Tus-Resumable") != "1.0.0" {
		http.Error(w, "bad upload", http.StatusBadRequest)
		return
	}
	data, err := io.ReadAll(r.Body)
	if err != nil || r.Header.Get("Upload-Length") != fmt.Sprint(len(data)) {
		http.Error(w, "bad length", http.StatusBadRequest)
		return
	}
	sum := sha256.Sum256(data)
	if r.Header.Get("x-signal-checksum-sha256") != base64.StdEncoding.EncodeToString(sum[:]) {
		http.Error(w, "bad checksum", http.StatusUnsupportedMediaType)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.FailUploads {
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
		return
	}
	s.Uploads[string(key)] = data
	w.Header().Set("Upload-Offset", fmt.Sprint(len(data)))
	w.WriteHeader(http.StatusCreated)
}

// DeviceLink is the link a new device shows (at the provisioning address "the-address"), and its provisioning private
// key.
func DeviceLink(capabilities string) (string, []byte) {
	private := bytes.Repeat([]byte{42}, 32)
	public, _ := curve25519.X25519(private, curve25519.Basepoint)
	key := base64.StdEncoding.EncodeToString(append([]byte{5}, public...))
	return "sgnl://linkdevice?uuid=the-address&pub_key=" + url.QueryEscape(key) + "&capabilities=" + capabilities, private
}

// PutFile puts a file on the CDN, as if uploaded with the key.
func (s *Server) PutFile(key string, data []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Uploads[key] = data
}

// DeleteFile takes a file off the CDN, as it does after a few weeks.
func (s *Server) DeleteFile(key string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.Uploads, key)
}

// UploadKeys are the CDN keys of what's on the CDN.
func (s *Server) UploadKeys() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Collect(maps.Keys(s.Uploads))
}

// Upload is what was uploaded with the CDN key.
func (s *Server) Upload(key string) []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.Uploads[key]
}

// Transfers are the transfer archive requests the device was sent.
func (s *Server) Transfers() []TransferArchiveRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]TransferArchiveRequest(nil), s.TransferArchives...)
}

// Envelope is the provisioning envelope sent to the address.
func (s *Server) Envelope(address string) []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.Envelopes[address]
}

// DecryptProvisionEnvelope decrypts a provisioning envelope with the device's provisioning private key, as the
// device does, returning the ProvisionMessage's fields by number.
func DecryptProvisionEnvelope(t *testing.T, private, envelope []byte) map[protowire.Number][]byte {
	t.Helper()
	fields := protoFields(t, envelope)
	public, body := fields[1], fields[2]
	shared, err := curve25519.X25519(private, public[1:])
	if err != nil {
		t.Fatal(err)
	}
	keys := make([]byte, 64)
	_, _ = io.ReadFull(hkdf.New(sha256.New, shared, nil, []byte("TextSecure Provisioning Message")), keys)
	mac := hmac.New(sha256.New, keys[32:])
	mac.Write(body[:len(body)-32])
	if body[0] != 1 || !hmac.Equal(mac.Sum(nil), body[len(body)-32:]) {
		t.Fatal("bad provisioning envelope MAC")
	}
	block, _ := aes.NewCipher(keys[:32])
	pt := bytes.Clone(body[17 : len(body)-32])
	cipher.NewCBCDecrypter(block, body[1:17]).CryptBlocks(pt, pt)
	return protoFields(t, pt[:len(pt)-int(pt[len(pt)-1])])
}

// protoFields reads a message's fields, by number: the bytes of length-delimited ones, and varints as one byte.
func protoFields(t *testing.T, b []byte) map[protowire.Number][]byte {
	t.Helper()
	out := make(map[protowire.Number][]byte)
	for len(b) > 0 {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 {
			t.Fatal("bad protobuf")
		}
		b = b[n:]
		switch typ {
		case protowire.BytesType:
			v, n := protowire.ConsumeBytes(b)
			if n < 0 {
				t.Fatal("bad protobuf")
			}
			out[num], b = v, b[n:]
		case protowire.VarintType:
			v, n := protowire.ConsumeVarint(b)
			if n < 0 {
				t.Fatal("bad protobuf")
			}
			out[num], b = []byte{byte(v)}, b[n:]
		default:
			t.Fatalf("unexpected protobuf wire type %d", typ)
		}
	}
	return out
}

// DecryptAttachment decrypts an attachment uploaded as Signal's apps send them, checking its digest, and takes off
// its padding.
func DecryptAttachment(t *testing.T, file, key, digest []byte, size int) []byte {
	t.Helper()
	if sum := sha256.Sum256(file); !bytes.Equal(sum[:], digest) {
		t.Fatal("attachment digest doesn't match")
	}
	mac := hmac.New(sha256.New, key[32:])
	mac.Write(file[:len(file)-32])
	if !hmac.Equal(mac.Sum(nil), file[len(file)-32:]) {
		t.Fatal("bad attachment MAC")
	}
	block, _ := aes.NewCipher(key[:32])
	pt := bytes.Clone(file[16 : len(file)-32])
	cipher.NewCBCDecrypter(block, file[:16]).CryptBlocks(pt, pt)
	return pt[:size]
}
