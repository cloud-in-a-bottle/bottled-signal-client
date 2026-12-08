package signalcli

import (
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	// Registers the sqlite3 driver.
	_ "github.com/mattn/go-sqlite3"
)

// Secrets are keys signal-cli keeps for the account that its JSON-RPC API doesn't expose, needed to write backups a
// phone can restore and to link devices.
type Secrets struct {
	ACI string
	// The 64-character Account Entropy Pool: the account's recovery key.
	RecoveryKey        string
	ProfileKey         []byte
	MediaRootBackupKey []byte

	// What the account signs in to Signal's servers with.
	Number   string
	DeviceID int
	Password string
	// Without the "PNI:" prefix signal-cli stores it with; empty if signal-cli doesn't have one.
	PNI                string
	ACIIdentity        IdentityKeyPair
	PNIIdentity        IdentityKeyPair
	AuthCredentialSalt []byte
}

// IdentityKeyPair is serialized as libsignal does: the public key with its 0x05 type byte (33 bytes), the private key
// as its 32 bytes.
type IdentityKeyPair struct {
	Public  []byte
	Private []byte
}

// ErrSecretsUnavailable means signal-cli doesn't (yet) have the account's keys.
var ErrSecretsUnavailable = errors.New("signal-cli doesn't have the account's keys")

type accountsFile struct {
	Accounts []struct {
		Number string `json:"number"`
		Path   string `json:"path"`
	} `json:"accounts"`
}

// accountFile is signal-cli's SignalAccount.Storage.
type accountFile struct {
	Number             string          `json:"number"`
	DeviceID           int             `json:"deviceId"`
	Password           string          `json:"password"`
	AccountEntropyPool string          `json:"accountEntropyPool"`
	AuthCredentialSalt string          `json:"authCredentialSalt"`
	ProfileKey         string          `json:"profileKey"`
	MediaRootBackupKey string          `json:"mediaRootBackupKey"`
	ACIAccountData     accountFileData `json:"aciAccountData"`
	PNIAccountData     accountFileData `json:"pniAccountData"`
}

type accountFileData struct {
	ServiceID          string `json:"serviceId"`
	IdentityPrivateKey string `json:"identityPrivateKey"`
	IdentityPublicKey  string `json:"identityPublicKey"`
}

func (d accountFileData) identity() (IdentityKeyPair, error) {
	var pair IdentityKeyPair
	var err error
	if pair.Public, err = decodeOptional(d.IdentityPublicKey); err != nil {
		return pair, fmt.Errorf("decoding an identity key: %w", err)
	}
	if pair.Private, err = decodeOptional(d.IdentityPrivateKey); err != nil {
		return pair, fmt.Errorf("decoding an identity key: %w", err)
	}
	return pair, nil
}

func decodeOptional(b64 string) ([]byte, error) {
	if b64 == "" {
		return nil, nil
	}
	return base64.StdEncoding.DecodeString(b64)
}

// accountPath finds the account's file: `<data-dir>/data/accounts.json` maps numbers to files in the same directory
// (signal-cli's AccountsStore and SignalAccount.Storage).
func accountPath(dataDir, number string) (string, error) {
	dir := filepath.Join(dataDir, "data")
	raw, err := os.ReadFile(filepath.Join(dir, "accounts.json"))
	if err != nil {
		return "", err
	}
	var accounts accountsFile
	if err = json.Unmarshal(raw, &accounts); err != nil {
		return "", fmt.Errorf("reading signal-cli's accounts.json: %w", err)
	}
	var found []string
	for _, a := range accounts.Accounts {
		if a.Number == number {
			found = append(found, a.Path)
		}
	}
	if len(found) != 1 {
		return "", fmt.Errorf("%w: signal-cli has %d accounts for %s", ErrSecretsUnavailable, len(found), number)
	}
	return filepath.Join(dir, found[0]), nil
}

func readAccountFile(dataDir, number string) (accountFile, error) {
	path, err := accountPath(dataDir, number)
	if err != nil {
		return accountFile{}, err
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return accountFile{}, err
	}
	var account accountFile
	if err = json.Unmarshal(raw, &account); err != nil {
		return accountFile{}, fmt.Errorf("reading signal-cli's account file: %w", err)
	}
	return account, nil
}

// IsPrimary reports whether signal-cli is the account's primary device (device 1, as registering makes it), rather
// than a device linked to a phone. Its API doesn't say; its account file does.
func IsPrimary(dataDir, number string) (bool, error) {
	account, err := readAccountFile(dataDir, number)
	if err != nil {
		return false, err
	}
	if account.DeviceID < 1 {
		return false, fmt.Errorf("signal-cli's account file for %s has no device ID", number)
	}
	return account.DeviceID == 1, nil
}

// DeviceCredentials are what signal-cli's device of the account signs in to Signal's servers with.
type DeviceCredentials struct {
	ACI      string
	DeviceID int
	Password string
}

// ReadDeviceCredentials reads signal-cli's device credentials from its storage.
func ReadDeviceCredentials(dataDir, number string) (DeviceCredentials, error) {
	account, err := readAccountFile(dataDir, number)
	if err != nil {
		return DeviceCredentials{}, err
	}
	creds := DeviceCredentials{ACI: account.ACIAccountData.ServiceID, DeviceID: account.DeviceID, Password: account.Password}
	if creds.ACI == "" || creds.DeviceID < 1 || creds.Password == "" {
		return DeviceCredentials{}, fmt.Errorf("signal-cli's account file for %s has no ACI, device ID or password", number)
	}
	return creds, nil
}

// ReadSecrets reads the account's keys from signal-cli's own storage.
func ReadSecrets(dataDir, number string) (Secrets, error) {
	account, err := readAccountFile(dataDir, number)
	if err != nil {
		return Secrets{}, err
	}
	if account.AccountEntropyPool == "" {
		return Secrets{}, fmt.Errorf("%w: it hasn't created a recovery key yet (it does on its first storage sync, "+
			"shortly after registering); try again in a minute", ErrSecretsUnavailable)
	}
	if account.ProfileKey == "" || account.ACIAccountData.ServiceID == "" {
		return Secrets{}, fmt.Errorf("%w: its account file has no profile key or ACI", ErrSecretsUnavailable)
	}
	s := Secrets{
		ACI: account.ACIAccountData.ServiceID, RecoveryKey: account.AccountEntropyPool,
		Number: account.Number, DeviceID: account.DeviceID, Password: account.Password,
		PNI: strings.TrimPrefix(account.PNIAccountData.ServiceID, "PNI:"),
	}
	if s.ProfileKey, err = base64.StdEncoding.DecodeString(account.ProfileKey); err != nil {
		return Secrets{}, fmt.Errorf("decoding the profile key: %w", err)
	}
	if s.MediaRootBackupKey, err = decodeOptional(account.MediaRootBackupKey); err != nil {
		return Secrets{}, fmt.Errorf("decoding the media root backup key: %w", err)
	}
	if s.AuthCredentialSalt, err = decodeOptional(account.AuthCredentialSalt); err != nil {
		return Secrets{}, fmt.Errorf("decoding the auth credential salt: %w", err)
	}
	if s.ACIIdentity, err = account.ACIAccountData.identity(); err != nil {
		return Secrets{}, err
	}
	if s.PNIIdentity, err = account.PNIAccountData.identity(); err != nil {
		return Secrets{}, err
	}
	return s, nil
}

// GroupMasterKeys reads each group's master key, by base64 group ID, from signal-cli's account database. (Its API
// doesn't expose them.)
func GroupMasterKeys(dataDir, number string) (map[string][]byte, error) {
	path, err := accountPath(dataDir, number)
	if err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite3", "file:"+filepath.Join(path+".d", "account.db")+"?mode=ro")
	if err != nil {
		return nil, err
	}
	defer db.Close()
	rows, err := db.Query("SELECT group_id, master_key FROM group_v2")
	if err != nil {
		return nil, fmt.Errorf("reading signal-cli's groups: %w", err)
	}
	defer rows.Close()
	keys := make(map[string][]byte)
	for rows.Next() {
		var groupID, masterKey []byte
		if err = rows.Scan(&groupID, &masterKey); err != nil {
			return nil, err
		}
		keys[base64.StdEncoding.EncodeToString(groupID)] = masterKey
	}
	return keys, rows.Err()
}
