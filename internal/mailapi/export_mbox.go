package mailapi

import (
	"bytes"
	"regexp"
	"strings"
	"time"
)

var mboxFromLine = regexp.MustCompile(`(?m)^(>*From )`)

// writeMboxrd appends one message in mboxrd form: a From_ separator, the
// stored bytes with every /^>*From / line quoted once more, a final newline,
// and a blank line.
func writeMboxrd(buf *bytes.Buffer, msg *NMMessage, raw []byte) {
	sender := senderAddress(msg.Headers["From"])
	if sender == "" || strings.ContainsAny(sender, " \t\r\n") {
		sender = "MAILER-DAEMON"
	}
	buf.WriteString("From " + sender + " " + time.Unix(msg.Timestamp, 0).UTC().Format(time.ANSIC) + "\n")
	escaped := mboxFromLine.ReplaceAll(raw, []byte(">$1"))
	buf.Write(escaped)
	if len(escaped) == 0 || escaped[len(escaped)-1] != '\n' {
		buf.WriteByte('\n')
	}
	buf.WriteByte('\n')
}
