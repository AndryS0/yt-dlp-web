package main

import (
	"crypto/tls"
	"log"
	"net"
	"os"
	"strings"
	"sync"
	"time"
)

// limitListener caps the number of open connections so a flood of clients
// cannot exhaust memory or file descriptors.
type limitListener struct {
	net.Listener
	slots     chan struct{}
	done      chan struct{}
	closeOnce sync.Once
}

func newLimitListener(l net.Listener, n int) net.Listener {
	return &limitListener{Listener: l, slots: make(chan struct{}, n), done: make(chan struct{})}
}

func (l *limitListener) Accept() (net.Conn, error) {
	select {
	case l.slots <- struct{}{}:
	case <-l.done:
		return nil, net.ErrClosed
	}
	c, err := l.Listener.Accept()
	if err != nil {
		<-l.slots
		return nil, err
	}
	return &limitConn{Conn: c, release: func() { <-l.slots }}, nil
}

func (l *limitListener) Close() error {
	l.closeOnce.Do(func() { close(l.done) })
	return l.Listener.Close()
}

type limitConn struct {
	net.Conn
	once    sync.Once
	release func()
}

func (c *limitConn) Close() error {
	err := c.Conn.Close()
	c.once.Do(c.release)
	return err
}

// certReloader serves the certificate from disk and picks up renewed files
// (e.g. from certbot) without a restart.
type certReloader struct {
	certFile, keyFile string
	mu                sync.Mutex
	cert              *tls.Certificate
	certMod, keyMod   time.Time
	nextCheck         time.Time
}

func newCertReloader(certFile, keyFile string) (*certReloader, error) {
	c := &certReloader{certFile: certFile, keyFile: keyFile}
	if err := c.load(); err != nil {
		return nil, err
	}
	return c, nil
}

func (c *certReloader) load() error {
	cs, err := os.Stat(c.certFile)
	if err != nil {
		return err
	}
	ks, err := os.Stat(c.keyFile)
	if err != nil {
		return err
	}
	cert, err := tls.LoadX509KeyPair(c.certFile, c.keyFile)
	if err != nil {
		return err
	}
	c.cert, c.certMod, c.keyMod = &cert, cs.ModTime(), ks.ModTime()
	return nil
}

func (c *certReloader) GetCertificate(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if now := time.Now(); now.After(c.nextCheck) {
		c.nextCheck = now.Add(time.Minute)
		cs, err1 := os.Stat(c.certFile)
		ks, err2 := os.Stat(c.keyFile)
		if err1 == nil && err2 == nil && (!cs.ModTime().Equal(c.certMod) || !ks.ModTime().Equal(c.keyMod)) {
			if err := c.load(); err != nil {
				log.Printf("tls: keeping the current certificate, reload failed: %v", err)
			} else {
				log.Printf("tls: certificate reloaded")
			}
		}
	}
	return c.cert, nil
}

// quietErrorLog drops the noise every public HTTPS server gets from
// scanners (failed handshakes) and passes everything else to stderr.
type quietErrorLog struct{}

func (quietErrorLog) Write(p []byte) (int, error) {
	s := string(p)
	if strings.Contains(s, "TLS handshake error") || strings.Contains(s, "http2: server: error reading preface") {
		return len(p), nil
	}
	return os.Stderr.Write(p)
}
