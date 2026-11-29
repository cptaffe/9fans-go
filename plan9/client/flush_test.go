package client_test

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sync"
	"testing"

	"9fans.net/go/plan9"
	"9fans.net/go/plan9/client"
)

type flushServer struct {
	conn  net.Conn
	out   chan *plan9.Fcall
	early bool
	gate  chan struct{}

	mu      sync.Mutex
	held    *plan9.Fcall
	busy    map[uint16]bool
	reads   chan uint16
	flushes chan uint16
	errs    []string
}

func newFlushServer(t *testing.T) (*flushServer, *client.Fsys) {
	c1, c2 := net.Pipe()
	t.Cleanup(func() { c1.Close(); c2.Close() })
	s := &flushServer{
		conn:    c2,
		out:     make(chan *plan9.Fcall, 64),
		busy:    make(map[uint16]bool),
		reads:   make(chan uint16, 64),
		flushes: make(chan uint16, 64),
	}
	go s.serve()
	conn, err := client.NewConn(c1)
	if err != nil {
		t.Fatal(err)
	}
	fs, err := conn.Attach(nil, "nobody", "")
	if err != nil {
		t.Fatal(err)
	}
	return s, fs
}

func (s *flushServer) serve() {
	go func() {
		for f := range s.out {
			if plan9.WriteFcall(s.conn, f) != nil {
				return
			}
		}
	}()
	for {
		f, err := plan9.ReadFcall(s.conn)
		if err != nil {
			return
		}
		if f.Type == plan9.Tversion {
			s.out <- &plan9.Fcall{Type: plan9.Rversion, Tag: plan9.NOTAG, Msize: f.Msize, Version: "9P2000"}
			continue
		}
		s.mu.Lock()
		if s.busy[f.Tag] {
			s.errs = append(s.errs, fmt.Sprintf("%v reuses tag %d", f.Type, f.Tag))
		}
		s.busy[f.Tag] = true
		s.mu.Unlock()
		switch f.Type {
		case plan9.Tattach:
			s.reply(&plan9.Fcall{Type: plan9.Rattach, Tag: f.Tag, Qid: plan9.Qid{Type: plan9.QTDIR}})
		case plan9.Twalk:
			s.reply(&plan9.Fcall{Type: plan9.Rwalk, Tag: f.Tag, Wqid: make([]plan9.Qid, len(f.Wname))})
		case plan9.Topen:
			s.reply(&plan9.Fcall{Type: plan9.Ropen, Tag: f.Tag})
		case plan9.Tclunk:
			s.reply(&plan9.Fcall{Type: plan9.Rclunk, Tag: f.Tag})
		case plan9.Tread:
			s.mu.Lock()
			hold := s.held == nil
			if hold {
				s.held = f
			}
			s.mu.Unlock()
			s.reads <- f.Tag
			if !hold {
				s.reply(&plan9.Fcall{Type: plan9.Rread, Tag: f.Tag, Data: []byte("now")})
			}
		case plan9.Tflush:
			s.flushes <- f.Oldtag
			go s.flush(f)
		}
	}
}

func (s *flushServer) flush(f *plan9.Fcall) {
	s.mu.Lock()
	held := s.held
	s.mu.Unlock()
	if s.early && held != nil && held.Tag == f.Oldtag {
		s.reply(&plan9.Fcall{Type: plan9.Rread, Tag: held.Tag, Data: []byte("late")})
		if s.gate != nil {
			<-s.gate
		}
	}
	s.mu.Lock()
	if held != nil && held.Tag == f.Oldtag && s.busy[f.Oldtag] {
		delete(s.busy, f.Oldtag)
	}
	s.mu.Unlock()
	s.reply(&plan9.Fcall{Type: plan9.Rflush, Tag: f.Tag})
}

func (s *flushServer) reply(f *plan9.Fcall) {
	s.mu.Lock()
	delete(s.busy, f.Tag)
	s.mu.Unlock()
	s.out <- f
}

func (s *flushServer) errors() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.errs...)
}

func TestReadContextFlush(t *testing.T) {
	s, fs := newFlushServer(t)
	fid, err := fs.Open("log", plan9.OREAD)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := fid.ReadContext(ctx, make([]byte, 64))
		done <- err
	}()
	tag := <-s.reads
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("ReadContext: %v, want context.Canceled", err)
	}
	if old := <-s.flushes; old != tag {
		t.Errorf("Tflush oldtag %d, want %d", old, tag)
	}
	b := make([]byte, 64)
	n, err := fid.Read(b)
	if err != nil || string(b[:n]) != "now" {
		t.Fatalf("Read after flush: %q, %v", b[:n], err)
	}
	if e := s.errors(); len(e) > 0 {
		t.Error(e)
	}
}

func TestReadContextReplyBeforeFlush(t *testing.T) {
	s, fs := newFlushServer(t)
	s.early = true
	fid, err := fs.Open("log", plan9.OREAD)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan string, 1)
	go func() {
		b := make([]byte, 64)
		n, err := fid.ReadContext(ctx, b)
		if err != nil {
			done <- err.Error()
			return
		}
		done <- string(b[:n])
	}()
	<-s.reads
	cancel()
	if got := <-done; got != "late" {
		t.Fatalf("ReadContext gave %q, want the reply that came before Rflush", got)
	}
}

func TestReadContextHoldsTag(t *testing.T) {
	for i := range 20 {
		s, fs := newFlushServer(t)
		s.early = true
		s.gate = make(chan struct{})
		fid, err := fs.Open("log", plan9.OREAD)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() {
			_, err := fid.ReadContext(ctx, make([]byte, 64))
			done <- err
		}()
		<-s.reads
		cancel()
		<-s.flushes
		for range 4 {
			f, err := fs.Open("x", plan9.OREAD)
			if err != nil {
				t.Fatal(err)
			}
			f.Close()
		}
		close(s.gate)
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		if e := s.errors(); len(e) > 0 {
			t.Fatalf("round %d: %v", i, e)
		}
	}
}
