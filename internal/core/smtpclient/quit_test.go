// Mailyard, Copyright (c) 2021-2026 YouSysAdmin

package smtpclient

import (
	"bufio"
	"net"
	"strings"
	"testing"
)

// The server took the message at the end of DATA. A 421 to the QUIT
// after it is not a failed send: reported as one, the message went out
// again through the next server or the next attempt.
func TestARefusedQuitIsNotAFailedSend(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = ln.Close() }()

	accepted := make(chan bool, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}

		defer func() { _ = conn.Close() }()

		r := bufio.NewReader(conn)
		say := func(s string) { _, _ = conn.Write([]byte(s + "\r\n")) }
		say("220 fake ESMTP")
		inData := false
		for {
			line, err := r.ReadString('\n')
			if err != nil {
				return
			}

			line = strings.TrimRight(line, "\r\n")
			switch {
			case inData && line == ".":
				inData = false
				accepted <- true
				say("250 queued")
			case inData:
			case line == "DATA":
				inData = true
				say("354 go")
			case line == "QUIT":
				say("421 closing")

				return
			default:
				say("250 ok")
			}
		}
	}()

	addr := ln.Addr().(*net.TCPAddr)
	err = Send(t.Context(), ServerConfig{Host: "127.0.0.1", Port: addr.Port, Encryption: "none"},
		&Message{From: "a@b.test", To: []string{"c@d.test"}, Subject: "s", Text: "t"})
	if err != nil {
		t.Errorf("Send = %v, want nil for a message the server accepted", err)
	}

	select {
	case <-accepted:
	default:
		t.Error("the server never accepted the message, so this proved nothing")
	}
}
