package smpp

import (
	"net"
	"sync"
	"testing"
	"time"

	"github.com/fiorix/go-smpp/v2/smpp/pdu"
)

func TestReceiverReconnectKeepsPDUHandlerOnItsSession(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()

	accepted := make(chan net.Conn, 2)
	serverErr := make(chan error, 1)
	go func() {
		for range 2 {
			conn, err := listener.Accept()
			if err != nil {
				serverErr <- err
				return
			}
			_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
			request, err := pdu.Decode(conn)
			if err == nil {
				response := pdu.NewBindReceiverResp()
				response.Header().Seq = request.Header().Seq
				err = response.SerializeTo(conn)
			}
			if err != nil {
				conn.Close()
				serverErr <- err
				return
			}
			accepted <- conn
		}
	}()

	received := make(chan uint32, 3)
	firstDone, secondDone := make(chan struct{}), make(chan struct{})
	releaseFirst := sync.OnceFunc(func() { close(firstDone) })
	releaseSecond := sync.OnceFunc(func() { close(secondDone) })
	r := &Receiver{
		Addr:         listener.Addr().String(),
		BindInterval: 20 * time.Millisecond,
		Handler: func(p pdu.Body) {
			seq := p.Header().Seq
			received <- seq
			switch seq {
			case 1:
				<-firstDone
			case 2:
				<-secondDone
			}
		},
	}
	status := r.Bind()
	defer r.Close()
	defer releaseFirst()
	defer releaseSecond()

	waitStatus := func(want ConnStatusID) {
		t.Helper()
		select {
		case got := <-status:
			if got == nil || got.Status() != want {
				t.Fatalf("expected status %v, got %v", want, got)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for %v", want)
		}
	}
	waitPDU := func(want uint32) {
		t.Helper()
		select {
		case got := <-received:
			if got != want {
				t.Fatalf("expected PDU %d, got %d", want, got)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for PDU %d", want)
		}
	}
	accept := func() net.Conn {
		t.Helper()
		select {
		case conn := <-accepted:
			return conn
		case err := <-serverErr:
			t.Fatal(err)
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for bind")
		}
		return nil
	}
	send := func(conn net.Conn, seq uint32) {
		t.Helper()
		if err := pdu.NewGenericNACKSeq(seq).SerializeTo(conn); err != nil {
			t.Fatal(err)
		}
	}

	first := accept()
	defer first.Close()
	waitStatus(Connected)
	send(first, 1)
	waitPDU(1)
	first.Close()
	waitStatus(Disconnected)

	var second net.Conn
	select {
	case second = <-accepted:
		// A premature rebind starts a second reader while the first
		// callback is still running. Hold the second reader and see
		// whether the retired reader can receive the next PDU.
		defer second.Close()
		waitStatus(Connected)
		send(second, 2)
		waitPDU(2)
		releaseFirst()
		send(second, 3)
		select {
		case got := <-received:
			t.Fatalf("retired handler received PDU %d from the new session", got)
		case <-time.After(500 * time.Millisecond):
			t.Fatal("reconnected before the previous handler exited")
		}
	case err := <-serverErr:
		t.Fatal(err)
	case <-time.After(250 * time.Millisecond):
		releaseFirst()
		second = accept()
	}

	defer second.Close()
	waitStatus(Connected)
	send(second, 2)
	waitPDU(2)
	releaseSecond()
	send(second, 3)
	waitPDU(3)
}
