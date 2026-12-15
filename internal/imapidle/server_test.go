package imapidle

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"fmt"
	"math/big"
	"net"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeServer is an in-process IMAP server over TLS on 127.0.0.1. Every test in
// this package talks to it; nothing here ever opens a connection off the
// loopback interface.
type fakeServer struct {
	t         *testing.T
	listener  net.Listener
	dialer    Dialer
	handle    func(*fakeSession)
	mu        sync.Mutex
	sessions  int
	closeOnce sync.Once
	done      chan struct{}
	wg        sync.WaitGroup
}

// fakeSession is one accepted connection, scripted line by line.
type fakeSession struct {
	t      *testing.T
	index  int
	conn   net.Conn
	reader *bufio.Reader
	closed <-chan struct{}
}

// done is closed when the test ends, so a script that deliberately goes silent
// still lets its goroutine exit.
func (s *fakeSession) done() <-chan struct{} { return s.closed }

func newFakeServer(t *testing.T, handle func(*fakeSession)) *fakeServer {
	t.Helper()
	certificate := testCertificate(t)
	listener, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{certificate}})
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	leaf, err := x509.ParseCertificate(certificate.Certificate[0])
	if err != nil {
		t.Fatal(err)
	}
	roots.AddCert(leaf)

	server := &fakeServer{t: t, listener: listener, handle: handle, done: make(chan struct{})}
	server.dialer = func(ctx context.Context, address string) (net.Conn, error) {
		dialer := &tls.Dialer{Config: &tls.Config{RootCAs: roots, ServerName: "localhost"}}
		return dialer.DialContext(ctx, "tcp", listener.Addr().String())
	}
	server.wg.Add(1)
	go server.accept()
	t.Cleanup(server.Close)
	return server
}

func (s *fakeServer) accept() {
	defer s.wg.Done()
	for {
		conn, err := s.listener.Accept()
		if err != nil {
			return
		}
		s.mu.Lock()
		s.sessions++
		index := s.sessions
		s.mu.Unlock()
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			defer conn.Close()
			// A session that the client abandons must not wedge the test.
			_ = conn.SetDeadline(time.Now().Add(30 * time.Second))
			session := &fakeSession{t: s.t, index: index, conn: conn, reader: bufio.NewReader(conn), closed: s.done}
			defer func() { _ = recover() }()
			s.handle(session)
		}()
	}
}

func (s *fakeServer) Close() {
	s.closeOnce.Do(func() {
		close(s.done)
		_ = s.listener.Close()
		s.wg.Wait()
	})
}

// Sessions reports how many connections have been accepted.
func (s *fakeServer) Sessions() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sessions
}

// waitSessions blocks until at least want connections have been accepted.
func (s *fakeServer) waitSessions(want int) bool {
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if s.Sessions() >= want {
			return true
		}
		time.Sleep(time.Millisecond)
	}
	return false
}

// send writes one CRLF-terminated line. A closed connection panics out of the
// session goroutine, which is recovered by the server.
func (s *fakeSession) send(format string, args ...any) {
	line := fmt.Sprintf(format, args...)
	if _, err := s.conn.Write([]byte(line + "\r\n")); err != nil {
		panic(err)
	}
}

// sendRaw writes bytes with no line framing, for literals.
func (s *fakeSession) sendRaw(text string) {
	if _, err := s.conn.Write([]byte(text)); err != nil {
		panic(err)
	}
}

func (s *fakeSession) readLine() string {
	line, err := s.reader.ReadString('\n')
	if err != nil {
		panic(err)
	}
	return strings.TrimRight(line, "\r\n")
}

// command reads one tagged command and splits it.
func (s *fakeSession) command() (tag, rest string) {
	line := s.readLine()
	tag, rest, _ = strings.Cut(line, " ")
	return tag, rest
}

// greet sends the server greeting, optionally advertising capabilities.
func (s *fakeSession) greet(capabilities string) {
	if capabilities == "" {
		s.send("* OK server ready")
		return
	}
	s.send("* OK [CAPABILITY IMAP4rev1 %s] server ready", capabilities)
}

// authenticate completes SASL PLAIN and returns the credentials it received.
func (s *fakeSession) authenticate(accept bool) (user, password string) {
	tag, rest := s.command()
	if !strings.EqualFold(rest, "AUTHENTICATE PLAIN") {
		s.t.Errorf("session %d: expected AUTHENTICATE PLAIN, got %q", s.index, rest)
	}
	s.send("+ ")
	decoded, err := base64.StdEncoding.DecodeString(s.readLine())
	if err != nil {
		s.t.Errorf("session %d: bad SASL payload: %v", s.index, err)
	}
	parts := strings.Split(string(decoded), "\x00")
	if len(parts) == 3 {
		user, password = parts[1], parts[2]
	}
	if !accept {
		s.send("%s NO [AUTHENTICATIONFAILED] credentials rejected", tag)
		return user, password
	}
	s.send("%s OK authenticated", tag)
	return user, password
}

// examine answers the read-only mailbox selection.
func (s *fakeSession) examine() {
	tag, rest := s.command()
	if !strings.HasPrefix(strings.ToUpper(rest), "EXAMINE ") {
		s.t.Errorf("session %d: expected EXAMINE, got %q", s.index, rest)
	}
	s.send("* FLAGS (\\Answered \\Seen)")
	s.send("%s OK [READ-ONLY] examined", tag)
}

// accept runs the whole handshake and returns the credentials seen.
func (s *fakeSession) accept(capabilities string) (user, password string) {
	s.greet(capabilities)
	user, password = s.authenticate(true)
	s.examine()
	return user, password
}

// idle consumes the IDLE command and confirms it, returning its tag.
func (s *fakeSession) idle() string {
	tag, rest := s.command()
	if !strings.EqualFold(rest, "IDLE") {
		s.t.Errorf("session %d: expected IDLE, got %q", s.index, rest)
	}
	s.send("+ idling")
	return tag
}

func testCertificate(t *testing.T) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "localhost"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
		DNSNames:              []string{"localhost"},
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, &template, &template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}
