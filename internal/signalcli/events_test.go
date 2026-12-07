package signalcli

import (
	"strings"
	"testing"

	"github.com/rs/zerolog"
)

// The envelope is kept exactly as signal-cli sent it, with fields this app doesn't model.
func TestDispatchKeepsTheRawEnvelope(t *testing.T) {
	raw := `{"account":"+1555","envelope":{"sourceUuid":"a","timestamp":5,"dataMessage":{"message":"hi"},"futureField":{"x":1}}}`
	var got Receive
	dispatch(raw, func(r Receive) { got = r }, zerolog.Nop())
	if got.Envelope == nil || *got.Envelope.DataMessage.Message != "hi" {
		t.Fatalf("decoded: %+v", got)
	}
	if !strings.Contains(string(got.RawEnvelope), `"futureField":{"x":1}`) || !strings.HasPrefix(string(got.RawEnvelope), `{"sourceUuid"`) {
		t.Fatalf("raw envelope: %s", got.RawEnvelope)
	}

	dispatch(`{"account":"+1555","exception":{"message":"m","type":"t"}}`, func(r Receive) { got = r }, zerolog.Nop())
	if got.RawEnvelope != nil {
		t.Fatalf("no envelope, but raw: %s", got.RawEnvelope)
	}
}
