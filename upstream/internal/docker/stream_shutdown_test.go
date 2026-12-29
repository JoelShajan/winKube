package docker

import (
	"net"
	"sync/atomic"
	"testing"
	"time"
)

type flushingPipe struct {
	net.Conn
	entered, release chan struct{}
	closes           atomic.Int32
}

func (p *flushingPipe) CloseWrite() error {
	close(p.entered)
	<-p.release
	return nil
}

func (p *flushingPipe) Close() error {
	p.closes.Add(1)
	return p.Conn.Close()
}

func TestCancelDuringPipeFlush(t *testing.T) {
	a, b := net.Pipe()
	defer b.Close()
	pipe := &flushingPipe{Conn: a, entered: make(chan struct{}), release: make(chan struct{})}
	s := &streamShutdown{conn: pipe}
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.finishInput()
	}()
	<-pipe.entered
	cancelled := make(chan struct{})
	go func() {
		s.close()
		close(cancelled)
	}()
	select {
	case <-cancelled:
	case <-time.After(3 * time.Second):
		close(pipe.release)
		t.Fatal("cancel blocked on flush")
	}
	if pipe.closes.Load() != 0 {
		t.Error("handle closed during flush")
	}
	if _, err := a.Read(make([]byte, 1)); err == nil {
		t.Error("cancellation did not interrupt I/O")
	}
	close(pipe.release)
	<-done
	s.close()
	if pipe.closes.Load() != 1 {
		t.Fatal("expected one full close")
	}
}

func TestInputAfterStreamClose(t *testing.T) {
	a, b := net.Pipe()
	defer b.Close()
	pipe := &flushingPipe{Conn: a, entered: make(chan struct{}), release: make(chan struct{})}
	close(pipe.release)
	s := &streamShutdown{conn: pipe}
	s.close()
	s.finishInput()
	select {
	case <-pipe.entered:
		t.Fatal("flushed a closed handle")
	default:
	}
}
