package exporter

import (
	"encoding/json"

	"google.golang.org/protobuf/encoding/protojson"

	"github.com/cloud-in-a-bottle/bottled-bridge-core/store"

	"github.com/cloud-in-a-bottle/bottled-signal-client/internal/backup/backuppb"
	"github.com/cloud-in-a-bottle/bottled-signal-client/internal/msgconv"
	"github.com/cloud-in-a-bottle/bottled-signal-client/internal/signalcli"
)

// text is a message's text for the backup, or nil if it has none. It comes from what Signal itself sent when that was
// kept (the envelope, or the chat item of an imported backup), so styles and mentions go back as Signal's own ranges.
// Otherwise it's the stored body, which is plain text with styles written out (eg *bold*).
func text(m store.ExportMessage) *backuppb.Text {
	if m.Body == "" {
		// Including deleted messages, whose originals mustn't bring the text back.
		return nil
	}
	if t := nativeText(m.Native); t != nil && t.GetBody() != "" {
		if len(t.GetBody()) > maxBodyBytes {
			// Ranges past the cut would point at nothing.
			return &backuppb.Text{Body: truncate(t.GetBody())}
		}
		return t
	}
	return &backuppb.Text{Body: truncate(m.Body)}
}

func nativeText(n *store.Native) *backuppb.Text {
	if n == nil {
		return nil
	}
	switch n.Type {
	case msgconv.NativeEnvelope:
		var env signalcli.Envelope
		if err := json.Unmarshal([]byte(n.Content), &env); err != nil {
			return nil
		}
		d := env.Content()
		if d == nil || d.Message == nil {
			return nil
		}
		t := &backuppb.Text{Body: *d.Message}
		for _, mention := range d.Mentions {
			if aci := aciBytes(mention.UUID); aci != nil {
				t.BodyRanges = append(t.BodyRanges, &backuppb.BodyRange{
					Start: uint32(mention.Start), Length: uint32(mention.Length),
					AssociatedValue: &backuppb.BodyRange_MentionAci{MentionAci: aci},
				})
			}
		}
		for _, s := range d.TextStyles {
			if style := backuppb.BodyRange_Style(backuppb.BodyRange_Style_value[s.Style]); style != backuppb.BodyRange_NONE {
				t.BodyRanges = append(t.BodyRanges, &backuppb.BodyRange{
					Start: uint32(s.Start), Length: uint32(s.Length),
					AssociatedValue: &backuppb.BodyRange_Style_{Style: style},
				})
			}
		}
		return t
	case msgconv.NativeBackupItem:
		var item backuppb.ChatItem
		if err := protojson.Unmarshal([]byte(n.Content), &item); err != nil {
			return nil
		}
		return item.GetStandardMessage().GetText()
	}
	return nil
}
