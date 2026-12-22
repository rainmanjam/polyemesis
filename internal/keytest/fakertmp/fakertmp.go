// Package fakertmp is a loopback RTMP server standing in for a platform's
// ingest in the stream-key test's tests. Nothing outside tests imports it.
package fakertmp

import (
	"net"
	"sync"
	"testing"

	"github.com/bluenviron/gortmplib"
)

// Mode is how the server treats a publisher.
type Mode string

const (
	Accept Mode = "accept"  // keeps reading until the publisher leaves
	Refuse Mode = "refuse"  // answers the publish with a typed refusal
	Drop   Mode = "drop"    // admits the publish, then closes the connection
	HangUp Mode = "hang-up" // closes before the RTMP handshake
	Silent Mode = "silent"  // never answers
)

// Server is one running fake.
type Server struct {
	URL  string // rtmp://127.0.0.1:port
	mode Mode

	mu        sync.Mutex
	published string
	conns     []net.Conn
}

// Published is the URL the last publisher asked for, query included.
func (s *Server) Published() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.published
}

// Start listens on a loopback port and stops with the test.
func Start(t testing.TB, mode Mode) *Server {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	s := &Server{URL: "rtmp://" + ln.Addr().String(), mode: mode}
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			s.mu.Lock()
			s.conns = append(s.conns, c)
			s.mu.Unlock()
			wg.Add(1)
			go func() {
				defer wg.Done()
				s.serve(c)
			}()
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		s.mu.Lock()
		for _, c := range s.conns {
			_ = c.Close()
		}
		s.mu.Unlock()
		wg.Wait()
	})
	return s
}

func (s *Server) serve(c net.Conn) {
	defer func() { _ = c.Close() }()
	switch s.mode {
	case HangUp:
		return
	case Silent:
		buf := make([]byte, 4096)
		for {
			if _, err := c.Read(buf); err != nil {
				return
			}
		}
	}
	sc := &gortmplib.ServerConn{RW: c}
	if sc.Initialize() != nil || sc.AcceptConn() != nil {
		return
	}
	if s.mode == Refuse {
		_ = sc.RejectAction()
		return
	}
	if sc.AcceptAction() != nil {
		return
	}
	s.mu.Lock()
	s.published = sc.URL.String()
	s.mu.Unlock()
	if s.mode == Drop {
		return
	}
	for {
		if _, err := sc.Read(); err != nil {
			return
		}
	}
}
