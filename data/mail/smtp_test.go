package mail

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"strings"
	"testing"
	"time"

	"github.com/eiicon-company/go-core/util/dsn"
)

// startTLSSMTP serves a minimal implicit-TLS SMTP session with httptest's certificate, which is
// valid for 127.0.0.1 and example.com. It returns the address and a pool that trusts the certificate.
func startTLSSMTP(t *testing.T) (string, *x509.CertPool) {
	t.Helper()

	hs := httptest.NewTLSServer(http.NotFoundHandler())
	certs := hs.TLS.Certificates
	pool := x509.NewCertPool()
	pool.AddCert(hs.Certificate())
	hs.Close()

	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: certs, MinVersion: tls.VersionTLS12})
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			_ = conn.SetDeadline(time.Now().Add(10 * time.Second)) // a stalled session fails the test instead of hanging it
			go serveSMTP(conn)
		}
	}()

	return ln.Addr().String(), pool
}

func serveSMTP(conn net.Conn) {
	defer conn.Close()
	tp := textproto.NewConn(conn)
	_ = tp.PrintfLine("220 test ESMTP")
	inData := false
	for {
		line, err := tp.ReadLine()
		if err != nil {
			return
		}
		if inData {
			if line == "." {
				inData = false
				_ = tp.PrintfLine("250 queued")
			}
			continue
		}
		switch cmd := strings.ToUpper(strings.Fields(line + " ")[0]); cmd {
		case "EHLO":
			_ = tp.PrintfLine("250-test")
			_ = tp.PrintfLine("250 AUTH PLAIN")
		case "AUTH":
			_ = tp.PrintfLine("235 ok")
		case "DATA":
			inData = true
			_ = tp.PrintfLine("354 go ahead")
		case "QUIT":
			_ = tp.PrintfLine("221 bye")
			return
		default:
			_ = tp.PrintfLine("250 ok")
		}
	}
}

func TestSMTPMailSendWithTLS(t *testing.T) {
	addr, pool := startTLSSMTP(t)

	tests := []struct {
		name       string
		serverName string
		rootCAs    *x509.CertPool
		wantErr    bool
	}{
		{name: "trusted certificate for the server name", serverName: "example.com", rootCAs: pool},
		{name: "certificate for another name", serverName: "mail.invalid", rootCAs: pool, wantErr: true},
		{name: "untrusted certificate", serverName: "example.com", rootCAs: x509.NewCertPool(), wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := &smtpMail{
				dsn: &dsn.MailDSN{
					User: "user", Password: "pass", Host: tt.serverName,
					Addr: addr, TLSServer: tt.serverName, TLS: true,
				},
				rootCAs: tt.rootCAs,
			}
			err := m.Send(&Data{
				To: []string{"to@example.com"}, From: "from@example.com",
				Subject: "subject", Text: []byte("body"),
			})
			if !tt.wantErr {
				if err != nil {
					t.Fatalf("Send() error = %v", err)
				}
				return
			}
			var verr *tls.CertificateVerificationError
			if !errors.As(err, &verr) {
				t.Fatalf("Send() error = %v, want a certificate verification error", err)
			}
		})
	}
}
