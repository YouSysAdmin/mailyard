// Mailyard, Copyright (c) 2021-2026 YouSysAdmin

package env

import (
	"strings"
	"testing"
)

// The bounds on received mail are on for a node that never heard of
// them, may be turned off, and may not be set so that a message of the
// allowed size never fits.
func TestTheReceivedMailBoundsAreChecked(t *testing.T) {
	t.Setenv("MAILYARD_RELAY_NODE_CONTROL_URL", "https://mail.example.com")
	t.Setenv("MAILYARD_RELAY_NODE_HOSTNAME", "node1.example.com")
	t.Setenv("MAILYARD_RELAY_NODE_INBOUND_ENABLED", "true")
	t.Chdir(t.TempDir())

	cfg, err := Load("")
	if err != nil {
		t.Fatal(err)
	}

	in := &cfg.RelayNode.Inbound
	if in.MaxQueuedBytes != 5<<30 || in.MaxQueuedMessages != 50000 || in.MinFreeBytes != 256<<20 {
		t.Errorf("defaults: %d bytes, %d messages, %d free", in.MaxQueuedBytes, in.MaxQueuedMessages, in.MinFreeBytes)
	}

	if err := cfg.ValidateNode(); err != nil {
		t.Fatalf("the defaults do not validate: %v", err)
	}

	for name, tc := range map[string]struct {
		bytes    int64
		messages int
		free     int64
		refused  string
	}{
		"all off":           {},
		"one message fits":  {bytes: in.MaxMessageSize},
		"below one message": {bytes: in.MaxMessageSize - 1, refused: "max_message_size"},
		"negative bytes":    {bytes: -1, refused: "negative"},
		"negative messages": {messages: -1, refused: "negative"},
		"negative reserve":  {free: -1, refused: "negative"},
	} {
		in.MaxQueuedBytes, in.MaxQueuedMessages, in.MinFreeBytes = tc.bytes, tc.messages, tc.free

		err := cfg.ValidateNode()
		if (err != nil) != (tc.refused != "") || err != nil && !strings.Contains(err.Error(), tc.refused) {
			t.Errorf("%s: %v, want a refusal naming %q", name, err, tc.refused)
		}
	}
}
