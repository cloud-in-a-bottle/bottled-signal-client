package signaltest

import (
	"bytes"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"

	// Registers the sqlite3 driver.
	_ "github.com/mattn/go-sqlite3"
)

// Keys in the account files WriteAccountFiles writes.
var (
	ProfileKey         = []byte("profile key profile key profile.")
	MediaRootBackupKey = bytes.Repeat([]byte{6}, 32)
	ACIIdentityPublic  = append([]byte{5}, bytes.Repeat([]byte{1}, 32)...)
)

// SelfPNI is the account's phone number identity, once WriteAccountFiles has written it.
const SelfPNI = "22222222-2222-4222-8222-222222222222"

// WriteAccountFiles writes signal-cli's own files for the account, with the keys a backup or linking a device needs
// (signal-cli's JSON-RPC API doesn't give them; they're read from these): its recovery key, profile key, identity
// keys, password and group keys.
func (h *Harness) WriteAccountFiles() {
	h.T.Helper()
	dir := filepath.Join(h.SignalDir, "data")
	if err := os.MkdirAll(filepath.Join(dir, "123456.d"), 0o700); err != nil {
		h.T.Fatal(err)
	}
	write := func(name string, v any) {
		data, err := json.Marshal(v)
		if err != nil {
			h.T.Fatal(err)
		}
		if err = os.WriteFile(filepath.Join(dir, name), data, 0o600); err != nil {
			h.T.Fatal(err)
		}
	}
	write("accounts.json", map[string]any{"accounts": []map[string]string{{"number": SelfNumber, "path": "123456"}}})
	b64 := base64.StdEncoding.EncodeToString
	write("123456", map[string]any{
		"number":             SelfNumber,
		"deviceId":           1,
		"password":           Password,
		"accountEntropyPool": RecoveryKey,
		"profileKey":         b64(ProfileKey),
		"mediaRootBackupKey": b64(MediaRootBackupKey),
		"authCredentialSalt": b64([]byte("salt salt salt!!")),
		"aciAccountData": map[string]string{
			"serviceId": SelfACI, "identityPublicKey": b64(ACIIdentityPublic), "identityPrivateKey": b64(bytes.Repeat([]byte{2}, 32)),
		},
		"pniAccountData": map[string]string{
			"serviceId": "PNI:" + SelfPNI, "identityPublicKey": b64(append([]byte{5}, bytes.Repeat([]byte{3}, 32)...)),
			"identityPrivateKey": b64(bytes.Repeat([]byte{4}, 32)),
		},
	})
	db, err := sql.Open("sqlite3", filepath.Join(dir, "123456.d", "account.db"))
	if err != nil {
		h.T.Fatal(err)
	}
	defer db.Close()
	groupID, err := base64.StdEncoding.DecodeString(GroupID)
	if err != nil {
		h.T.Fatal(err)
	}
	if _, err = db.Exec("CREATE TABLE group_v2 (group_id BLOB, master_key BLOB)"); err != nil {
		h.T.Fatal(err)
	}
	if _, err = db.Exec("INSERT INTO group_v2 VALUES (?, ?)", groupID, GroupMasterKey); err != nil {
		h.T.Fatal(err)
	}
}
