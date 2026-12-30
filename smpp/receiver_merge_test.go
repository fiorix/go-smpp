// Copyright 2015 go-smpp authors. All rights reserved.
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package smpp

import (
	"slices"
	"testing"
	"time"

	"github.com/fiorix/go-smpp/v2/smpp/pdu"
	"github.com/fiorix/go-smpp/v2/smpp/pdu/pdufield"
	"github.com/fiorix/go-smpp/v2/smpp/smpptest"
)

// concat8Part builds a deliver_sm whose short_message body carries an
// 8-bit reference (IEI 0x00) concatenation UDH followed by text.
func concat8Part(refNum, total, seq byte, text string) pdu.Body {
	udh := []byte{0x05, 0x00, 0x03, refNum, total, seq}
	return deliverSMWithUDH(append(udh, []byte(text)...))
}

// concat16Part builds a deliver_sm whose short_message body carries a
// 16-bit reference (IEI 0x08) concatenation UDH followed by text.
func concat16Part(refHi, refLo, total, seq byte, text string) pdu.Body {
	udh := []byte{0x06, 0x08, 0x04, refHi, refLo, total, seq}
	return deliverSMWithUDH(append(udh, []byte(text)...))
}

func deliverSMWithUDH(body []byte) pdu.Body {
	p := pdu.NewDeliverSM()
	f := p.Fields()
	f.Set(pdufield.SourceAddr, "src")
	f.Set(pdufield.DestinationAddr, "dst")
	f.Set(pdufield.ESMClass, uint8(0x40)) // UDHI
	f.Set(pdufield.ShortMessage, body)
	return p
}

func newMergingReceiver(t *testing.T, mergeInterval, cleanupInterval time.Duration) (*smpptest.Server, *Receiver, chan pdu.Body) {
	t.Helper()
	s := smpptest.NewUnstartedServer()
	// Drop client-originated PDUs (otherwise EchoHandler would echo
	// the receiver's auto deliver_sm_resp back, polluting our channel).
	s.Handler = func(c smpptest.Conn, p pdu.Body) {}
	s.Start()
	rc := make(chan pdu.Body, 4)
	r := &Receiver{
		Addr:                 s.Addr(),
		User:                 smpptest.DefaultUser,
		Passwd:               smpptest.DefaultPasswd,
		MergeInterval:        mergeInterval,
		MergeCleanupInterval: cleanupInterval,
		Handler:              func(p pdu.Body) { rc <- p },
	}
	conn := <-r.Bind()
	if conn.Status() != Connected {
		t.Fatalf("bind: %v", conn.Error())
	}
	return s, r, rc
}

func waitForPDU(t *testing.T, rc <-chan pdu.Body) pdu.Body {
	t.Helper()
	select {
	case p := <-rc:
		return p
	case <-time.After(2 * time.Second):
		t.Fatal("timeout waiting for merged PDU")
	}
	return nil
}

func TestReceiverMergeUDH8Bit(t *testing.T) {
	s, r, rc := newMergingReceiver(t, time.Second, 100*time.Millisecond)
	defer r.Close()
	defer s.Close()

	s.BroadcastMessage(concat8Part(42, 2, 1, "hello "))
	s.BroadcastMessage(concat8Part(42, 2, 2, "world"))

	got := waitForPDU(t, rc)
	body := got.Fields()[pdufield.ShortMessage].Bytes()
	if string(body) != "hello world" {
		t.Fatalf("merged body: want %q, have %q", "hello world", string(body))
	}
	select {
	case extra := <-rc:
		t.Fatalf("unexpected extra PDU: %#v", extra)
	case <-time.After(50 * time.Millisecond):
	}
}

func TestReceiverMergeUDH16Bit(t *testing.T) {
	s, r, rc := newMergingReceiver(t, time.Second, 100*time.Millisecond)
	defer r.Close()
	defer s.Close()

	// Reference number = 0x1234 (4660).
	s.BroadcastMessage(concat16Part(0x12, 0x34, 2, 1, "foo "))
	s.BroadcastMessage(concat16Part(0x12, 0x34, 2, 2, "bar"))

	got := waitForPDU(t, rc)
	body := got.Fields()[pdufield.ShortMessage].Bytes()
	if string(body) != "foo bar" {
		t.Fatalf("merged body: want %q, have %q", "foo bar", string(body))
	}
}

func TestReceiverMergeOutOfOrder(t *testing.T) {
	s, r, rc := newMergingReceiver(t, time.Second, 100*time.Millisecond)
	defer r.Close()
	defer s.Close()

	s.BroadcastMessage(concat8Part(7, 2, 2, "B"))
	s.BroadcastMessage(concat8Part(7, 2, 1, "A"))

	got := waitForPDU(t, rc)
	body := got.Fields()[pdufield.ShortMessage].Bytes()
	if string(body) != "AB" {
		t.Fatalf("merged body: want %q, have %q", "AB", string(body))
	}
}

func TestReceiverMergeDeletesOnSuccess(t *testing.T) {
	s, r, rc := newMergingReceiver(t, time.Second, 100*time.Millisecond)
	defer r.Close()
	defer s.Close()

	s.BroadcastMessage(concat8Part(99, 2, 1, "x"))
	s.BroadcastMessage(concat8Part(99, 2, 2, "y"))
	waitForPDU(t, rc)

	if n := r.mergeHoldersLen(); n != 0 {
		t.Fatalf("merge map should be empty after success, have %d", n)
	}
}

func TestReceiverMergeCleanerExpires(t *testing.T) {
	s, r, _ := newMergingReceiver(t, 50*time.Millisecond, 20*time.Millisecond)
	defer r.Close()
	defer s.Close()

	s.BroadcastMessage(concat8Part(123, 2, 1, "alone"))

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if r.mergeHoldersLen() == 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("mergeCleaner did not evict expired entry; map size = %d", r.mergeHoldersLen())
}

func TestReceiverNonUDHIPDUNotMerged(t *testing.T) {
	s, r, rc := newMergingReceiver(t, time.Second, 100*time.Millisecond)
	defer r.Close()
	defer s.Close()

	p := pdu.NewDeliverSM()
	f := p.Fields()
	f.Set(pdufield.SourceAddr, "src")
	f.Set(pdufield.DestinationAddr, "dst")
	f.Set(pdufield.ShortMessage, []byte("plain"))
	s.BroadcastMessage(p)

	got := waitForPDU(t, rc)
	body := got.Fields()[pdufield.ShortMessage].Bytes()
	if string(body) != "plain" {
		t.Fatalf("non-UDHI body: want %q, have %q", "plain", string(body))
	}
}

// mergePart is one part of a concatenated message with an 8-bit reference.
type mergePart struct {
	src, dst        string
	ref, total, seq byte
	text            string
}

func (mp mergePart) pdu() pdu.Body {
	p := concat8Part(mp.ref, mp.total, mp.seq, mp.text)
	p.Fields().Set(pdufield.SourceAddr, mp.src)
	p.Fields().Set(pdufield.DestinationAddr, mp.dst)
	return p
}

// mergedMessage is what the Handler gets for a reassembled message.
type mergedMessage struct {
	src, dst, body string
}

// sendParts sends parts followed by a plain message, and returns everything
// the Handler got before that message. PDUs are handled in order, so all parts
// have been processed by the time it returns.
func sendParts(t *testing.T, s *smpptest.Server, rc <-chan pdu.Body, parts ...mergePart) []mergedMessage {
	t.Helper()
	const end = "end of parts"
	for _, mp := range parts {
		s.BroadcastMessage(mp.pdu())
	}
	p := pdu.NewDeliverSM()
	p.Fields().Set(pdufield.ShortMessage, []byte(end))
	s.BroadcastMessage(p)

	var got []mergedMessage
	for {
		f := waitForPDU(t, rc).Fields()
		m := mergedMessage{
			src:  f[pdufield.SourceAddr].String(),
			dst:  f[pdufield.DestinationAddr].String(),
			body: string(f[pdufield.ShortMessage].Bytes()),
		}
		if m.body == end {
			return got
		}
		got = append(got, m)
	}
}

func TestReceiverMergeSharedReference(t *testing.T) {
	tests := []struct {
		name  string
		parts []mergePart
		want  []mergedMessage
		held  int // Incomplete messages left after all parts.
	}{
		{
			name: "last part of another sender arrives first",
			parts: []mergePart{
				{"1002", "4000", 9, 2, 2, "other"},
				{"1001", "4000", 9, 2, 1, "hello "},
				{"1001", "4000", 9, 2, 2, "world"},
			},
			want: []mergedMessage{{"1001", "4000", "hello world"}},
			held: 1,
		},
		{
			name: "last part of another sender arrives in between",
			parts: []mergePart{
				{"1001", "4000", 9, 2, 1, "hello "},
				{"1002", "4000", 9, 2, 2, "other"},
				{"1001", "4000", 9, 2, 2, "world"},
			},
			want: []mergedMessage{{"1001", "4000", "hello world"}},
			held: 1,
		},
		{
			name: "missing part is not taken from another sender",
			parts: []mergePart{
				{"1002", "4000", 9, 2, 1, "other "},
				{"1001", "4000", 9, 2, 2, "world"},
			},
			held: 2,
		},
		{
			name: "interleaved senders",
			parts: []mergePart{
				{"1001", "4000", 9, 2, 1, "hello "},
				{"1002", "4000", 9, 2, 1, "good "},
				{"1001", "4000", 9, 2, 2, "world"},
				{"1002", "4000", 9, 2, 2, "morning"},
			},
			want: []mergedMessage{
				{"1001", "4000", "hello world"},
				{"1002", "4000", "good morning"},
			},
		},
		{
			name: "interleaved destinations",
			parts: []mergePart{
				{"1001", "4000", 9, 2, 1, "hello "},
				{"1001", "5000", 9, 2, 1, "good "},
				{"1001", "4000", 9, 2, 2, "world"},
				{"1001", "5000", 9, 2, 2, "morning"},
			},
			want: []mergedMessage{
				{"1001", "4000", "hello world"},
				{"1001", "5000", "good morning"},
			},
		},
		{
			name: "different number of parts",
			parts: []mergePart{
				{"1001", "4000", 9, 2, 1, "hello "},
				{"1001", "4000", 9, 3, 1, "a"},
				{"1001", "4000", 9, 3, 2, "b"},
				{"1001", "4000", 9, 3, 3, "c"},
				{"1001", "4000", 9, 2, 2, "world"},
			},
			want: []mergedMessage{
				{"1001", "4000", "abc"},
				{"1001", "4000", "hello world"},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			s, r, rc := newMergingReceiver(t, time.Minute, time.Second)
			defer r.Close()
			defer s.Close()

			got := sendParts(t, s, rc, tt.parts...)
			if !slices.Equal(got, tt.want) {
				t.Errorf("merged messages: want %q, have %q", tt.want, got)
			}
			if n := r.mergeHoldersLen(); n != tt.held {
				t.Errorf("incomplete messages: want %d, have %d", tt.held, n)
			}
		})
	}
}

func TestReceiverMergeSourceTON(t *testing.T) {
	s, r, rc := newMergingReceiver(t, time.Minute, time.Second)
	defer r.Close()
	defer s.Close()

	// An alphanumeric sender can spell out the digits of a phone number.
	other := mergePart{"1001", "4000", 9, 2, 1, "other "}.pdu()
	other.Fields().Set(pdufield.SourceAddrTON, uint8(5))
	s.BroadcastMessage(other)

	got := sendParts(t, s, rc,
		mergePart{"1001", "4000", 9, 2, 1, "hello "},
		mergePart{"1001", "4000", 9, 2, 2, "world"},
	)
	want := []mergedMessage{{"1001", "4000", "hello world"}}
	if !slices.Equal(got, want) {
		t.Fatalf("merged messages: want %q, have %q", want, got)
	}
}

func TestReceiverMergeInvalidPartNumber(t *testing.T) {
	tests := []struct {
		name       string
		total, seq byte
	}{
		{"zero parts", 0, 1},
		{"part number zero", 2, 0},
		{"part number above number of parts", 2, 3},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			s, r, rc := newMergingReceiver(t, time.Minute, time.Second)
			defer r.Close()
			defer s.Close()

			invalid := mergePart{"1001", "4000", 9, tt.total, tt.seq, "invalid"}
			got := sendParts(t, s, rc,
				invalid,
				mergePart{"1001", "4000", 9, 2, 1, "hello "},
				mergePart{"1001", "4000", 9, 2, 2, "world"},
				invalid,
			)
			want := []mergedMessage{{"1001", "4000", "hello world"}}
			if !slices.Equal(got, want) {
				t.Errorf("merged messages: want %q, have %q", want, got)
			}
			if n := r.mergeHoldersLen(); n != 0 {
				t.Errorf("incomplete messages: want 0, have %d", n)
			}
		})
	}
}

func TestReceiverMergeInvalidPartNumber16Bit(t *testing.T) {
	s, r, rc := newMergingReceiver(t, time.Minute, time.Second)
	defer r.Close()
	defer s.Close()

	s.BroadcastMessage(concat16Part(0x12, 0x34, 0, 1, "invalid"))
	sendParts(t, s, rc)
	if n := r.mergeHoldersLen(); n != 0 {
		t.Fatalf("incomplete messages: want 0, have %d", n)
	}
}

func TestReceiverMergeCleanerSharedReference(t *testing.T) {
	s, r, rc := newMergingReceiver(t, time.Minute, 10*time.Millisecond)
	defer r.Close()
	defer s.Close()

	sendParts(t, s, rc,
		mergePart{"1001", "4000", 9, 2, 1, "hello "},
		mergePart{"1002", "4000", 9, 2, 1, "expired"},
		mergePart{"1003", "4000", 9, 2, 1, "expired"},
	)
	if n := r.mergeHoldersLen(); n != 3 {
		t.Fatalf("incomplete messages: want 3, have %d", n)
	}

	r.mg.Lock()
	for _, mh := range r.mg.mergeHolders {
		if mh.MessageParts[0].Data.String() == "expired" {
			mh.LastWriteTime = time.Now().Add(-2 * r.MergeInterval)
		}
	}
	r.mg.Unlock()

	deadline := time.Now().Add(2 * time.Second)
	for r.mergeHoldersLen() != 1 {
		if time.Now().After(deadline) {
			t.Fatalf("mergeCleaner did not evict expired entries; map size = %d", r.mergeHoldersLen())
		}
		time.Sleep(10 * time.Millisecond)
	}

	got := sendParts(t, s, rc, mergePart{"1001", "4000", 9, 2, 2, "world"})
	want := []mergedMessage{{"1001", "4000", "hello world"}}
	if !slices.Equal(got, want) {
		t.Fatalf("merged messages: want %q, have %q", want, got)
	}
}
