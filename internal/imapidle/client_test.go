package imapidle

import (
	"bufio"
	"net"
	"strings"
	"testing"
)

func TestReadLineSkipsMultipleLiterals(t *testing.T) {
	cConn, sConn := net.Pipe()
	defer cConn.Close()
	defer sConn.Close()

	go func() {
		_, _ = sConn.Write([]byte("* 1 FETCH (ENVELOPE ({5}\r\nhello {6+}\r\nworld!))\r\n* 2 EXISTS\r\n"))
		_ = sConn.Close()
	}()

	c := newClient(cConn)
	line1, err := c.readLine()
	if err != nil {
		t.Fatalf("line1 err=%v", err)
	}
	if !strings.Contains(line1, "FETCH") {
		t.Fatalf("unexpected line1=%q", line1)
	}
	line2, err := c.readLine()
	if err != nil {
		t.Fatalf("line2 err=%v", err)
	}
	if line2 != "* 2 EXISTS" {
		t.Fatalf("stream desynchronized after multi-literal: got %q, want %q", line2, "* 2 EXISTS")
	}
}

func TestHasCapabilityQueriesPostAuthWhenPreAuthOmitsIdle(t *testing.T) {
	cConn, sConn := net.Pipe()
	defer cConn.Close()
	defer sConn.Close()

	gotCapabilityCmd := false
	done := make(chan struct{})
	go func() {
		defer close(done)
		r := bufio.NewReader(sConn)
		// Pre-auth greeting advertises capabilities WITHOUT IDLE (like Dovecot).
		_, _ = sConn.Write([]byte("* OK [CAPABILITY IMAP4rev1 AUTH=PLAIN] ready\r\n"))
		line, _ := r.ReadString('\n') // a1 AUTHENTICATE PLAIN
		tag1, _, _ := strings.Cut(strings.TrimSpace(line), " ")
		_, _ = sConn.Write([]byte("+ \r\n"))
		_, _ = r.ReadString('\n') // SASL payload
		// Post-auth OK without inline [CAPABILITY ...].
		_, _ = sConn.Write([]byte(tag1 + " OK logged in\r\n"))
		// Expect post-auth CAPABILITY query.
		line, _ = r.ReadString('\n')
		tag2, rest, _ := strings.Cut(strings.TrimSpace(line), " ")
		if strings.EqualFold(rest, "CAPABILITY") {
			gotCapabilityCmd = true
			_, _ = sConn.Write([]byte("* CAPABILITY IMAP4rev1 IDLE\r\n"))
			_, _ = sConn.Write([]byte(tag2 + " OK done\r\n"))
		}
	}()

	c := newClient(cConn)
	if err := c.readGreeting(); err != nil {
		t.Fatal(err)
	}
	if err := c.authenticate("user", "pass"); err != nil {
		t.Fatal(err)
	}
	ok, err := c.hasCapability("IDLE")
	if err != nil {
		t.Fatal(err)
	}
	<-done
	if !gotCapabilityCmd || !ok {
		t.Fatalf("gotCapabilityCmd=%v hasIdle=%v", gotCapabilityCmd, ok)
	}
}
