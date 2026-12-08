package connector_test

import (
	"encoding/json"
	"errors"
	"testing"

	"maunium.net/go/mautrix/bridgev2"

	"github.com/cloud-in-a-bottle/bottled-signal-client/internal/connector"
	"github.com/cloud-in-a-bottle/bottled-signal-client/internal/signalcli"
	"github.com/cloud-in-a-bottle/bottled-signal-client/internal/signaltest"
)

func TestLinkToPhone(t *testing.T) {
	h := signaltest.Start(t)
	h.Unregister()
	scans := 0
	historyKey := []byte("the key for the history, 32 byte")
	h.Daemon.FinishLink = func(uri string) (signalcli.LinkedAccount, error) {
		scans++
		if scans == 1 {
			return signalcli.LinkedAccount{}, errors.New("Link request timed out, please try again.")
		}
		h.WriteAccountFile(signaltest.LinkedDeviceID)
		account := signalcli.ListedAccount{Number: signaltest.SelfNumber, ACI: self}
		h.Daemon.SetAccounts(account)
		return signalcli.LinkedAccount{ListedAccount: account, EphemeralBackupKey: historyKey}, nil
	}
	var gotNumber string
	var gotKey []byte
	h.Conn.OnHistoryKey = func(number string, key []byte) { gotNumber, gotKey = number, key }

	step, err := h.Svc.StartLogin(h.Ctx, connector.FlowLink)
	if err != nil || step.Type != bridgev2.LoginStepTypeDisplayAndWait || step.DisplayAndWaitParams.Type != bridgev2.LoginDisplayTypeQR {
		t.Fatalf("first step: %+v, %v", step, err)
	}
	first := step.DisplayAndWaitParams.Data
	// Nobody scanned the first link in time: a new one is shown.
	step, err = h.Svc.WaitLogin(h.Ctx)
	if err != nil || step.Type != bridgev2.LoginStepTypeDisplayAndWait || step.DisplayAndWaitParams.Data == first {
		t.Fatalf("after the first link timed out: %+v, %v", step, err)
	}
	second := step.DisplayAndWaitParams.Data
	step, err = h.Svc.WaitLogin(h.Ctx)
	if err != nil || step.Type != bridgev2.LoginStepTypeComplete {
		t.Fatalf("after scanning: %+v, %v", step, err)
	}
	var finished struct {
		DeviceLinkURI string `json:"deviceLinkUri"`
		DeviceName    string `json:"deviceName"`
	}
	calls := h.Daemon.Calls("finishLink")
	if err = json.Unmarshal(calls[len(calls)-1], &finished); err != nil {
		t.Fatal(err)
	}
	if finished.DeviceLinkURI != second || finished.DeviceName != "Bottled Signal" {
		t.Fatalf("finishLink: %+v", finished)
	}

	// The phone sent a key for the history it's transferring: it goes to what receives it.
	if gotNumber != signaltest.SelfNumber || string(gotKey) != string(historyKey) {
		t.Fatalf("history key: %q for %q", gotKey, gotNumber)
	}

	h.Connected(step.CompleteParams.UserLogin)
	if !h.Login.Client.(*connector.Client).Linked() {
		t.Fatal("a linked login isn't marked as linked")
	}
	h.Push(signaltest.Text(alice, 1_700_000_000_000, "hello there", ""))
	if msgs := h.WaitForMessages(aliceDM, 1); msgs[0].Body != "hello there" {
		t.Fatalf("message: %+v", msgs[0])
	}
}

func TestLoginKnowsPrimaryFromLinked(t *testing.T) {
	if signaltest.New(t).Login.Client.(*connector.Client).Linked() {
		t.Fatal("a registered account is marked as linked")
	}
	// Logging back in to an account signal-cli is linked to (the "existing" flow) finds it's linked.
	if !signaltest.NewLinked(t).Login.Client.(*connector.Client).Linked() {
		t.Fatal("a linked account isn't marked as linked")
	}
}
