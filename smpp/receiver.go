// Copyright 2015 go-smpp authors. All rights reserved.
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package smpp

import (
	"bytes"
	"crypto/tls"
	"fmt"
	"sync"
	"time"

	"github.com/fiorix/go-smpp/v2/smpp/pdu"
	"github.com/fiorix/go-smpp/v2/smpp/pdu/pdufield"
)

// Receiver implements an SMPP client receiver.
type Receiver struct {
	Addr                 string        // Server address in form of host:port.
	User                 string        // Username.
	Passwd               string        // Password.
	SystemType           string        // System type, default empty.
	EnquireLink          time.Duration // Enquire link interval, default 10s.
	EnquireLinkTimeout   time.Duration // Max time without an EnquireLink response before the connection is considered down.
	BindInterval         time.Duration // Bind retry interval. If zero, an exponential backoff is used.
	MergeInterval        time.Duration // Time to wait for the remaining parts of a multi-part SM. If zero, merging is disabled.
	MergeCleanupInterval time.Duration // How often to evict expired partial messages. Defaults to 1s when MergeInterval > 0.
	TLS                  *tls.Config   // TLS client settings, optional.
	Handler              HandlerFunc   // Called for each incoming PDU.
	SkipAutoRespondIDs   []pdu.ID      // PDU IDs for which the auto-response is suppressed.

	chanClose chan struct{}

	// State used to merge multi-part incoming messages. Populated only
	// when MergeInterval > 0 and an incoming PDU carries a UDH.
	mg struct {
		mergeHolders map[mergeKey]*MergeHolder
		sync.Mutex
	}

	cl struct {
		*client
		sync.Mutex
	}
}

// HandlerFunc is the handler function that a Receiver calls
// when a new PDU arrives.
type HandlerFunc func(p pdu.Body)

// MergeHolder is a struct which holds the slice of MessageParts for the merging of a long incoming message.
type MergeHolder struct {
	MessageID     int
	MessageParts  []*MessagePart // Slice with the parts of the message
	PartsCount    int
	LastWriteTime time.Time
}

// MessagePart is a struct which holds the data of the part of a long incoming message.
type MessagePart struct {
	PartID int
	Data   *bytes.Buffer
}

// Bind starts the Receiver. It creates a persistent connection
// to the server, update its status via the returned channel,
// and calls the registered Handler when new PDU arrives.
//
// Bind implements the ClientConn interface.
func (r *Receiver) Bind() <-chan ConnStatus {
	r.cl.Lock()
	defer r.cl.Unlock()

	r.chanClose = make(chan struct{})

	if r.cl.client != nil {
		return r.cl.Status
	}

	c := &client{
		Addr:               r.Addr,
		TLS:                r.TLS,
		EnquireLink:        r.EnquireLink,
		EnquireLinkTimeout: r.EnquireLinkTimeout,
		Status:             make(chan ConnStatus, 1),
		BindFunc:           r.bindFunc,
		BindInterval:       r.BindInterval,
	}
	r.cl.client = c

	c.init()

	// Set up message merging before starting the connect goroutine, so
	// bindFunc's clear-on-rebind and the cleanup goroutine never race
	// with this initial map allocation.
	if r.MergeInterval > 0 {
		if r.MergeCleanupInterval == 0 {
			r.MergeCleanupInterval = 1 * time.Second
		}
		r.mg.Lock()
		r.mg.mergeHolders = make(map[mergeKey]*MergeHolder)
		r.mg.Unlock()
		go r.mergeCleaner()
	}

	go c.Bind()

	return c.Status
}

func (r *Receiver) bindFunc(c Conn) error {
	p := pdu.NewBindReceiver()
	f := p.Fields()
	f.Set(pdufield.SystemID, r.User)
	f.Set(pdufield.Password, r.Passwd)
	f.Set(pdufield.SystemType, r.SystemType)
	resp, err := bind(c, p)
	if err != nil {
		return err
	}
	if resp.Header().ID != pdu.BindReceiverRespID {
		return fmt.Errorf("unexpected response for BindReceiver: %s",
			resp.Header().ID)
	}

	// Clean the map in case of rebind, because message id numbering resets after reconnection
	// and older IDs are no longer valid
	if r.MergeInterval > 0 {
		r.mg.Lock()
		r.mg.mergeHolders = make(map[mergeKey]*MergeHolder)
		r.mg.Unlock()
	}

	// Always start handlePDU so the inbox channel is drained even when
	// the user has not configured a Handler. Otherwise the unbuffered
	// inbox blocks the client read loop on the first inbound PDU.
	go r.handlePDU()

	return nil
}

func idInList(id pdu.ID, list []pdu.ID) bool {
	for _, x := range list {
		if x == id {
			return true
		}
	}
	return false
}

func (r *Receiver) handlePDU() {
	autoRespondDeliver := !idInList(pdu.DeliverSMID, r.SkipAutoRespondIDs)

	for {
		p, err := r.cl.Read()
		if err != nil || p == nil {
			break
		}

		if p.Header().ID == pdu.DeliverSMID && autoRespondDeliver {
			r.cl.Write(pdu.NewDeliverSMRespSeq(p.Header().Seq))
		}

		if r.MergeInterval == 0 || !hasUDHI(p) {
			r.deliver(p)
			continue
		}

		sm, ok := p.Fields()[pdufield.ShortMessage].(*pdufield.SM)
		if !ok {
			continue
		}

		merged, ready := r.tryMerge(p.Fields(), sm.Data)
		if !ready {
			continue
		}
		p.Fields().Set(pdufield.ShortMessage, merged)
		r.deliver(p)
	}
}

// deliver hands p to the user handler, if one is configured.
func (r *Receiver) deliver(p pdu.Body) {
	if r.Handler != nil {
		r.Handler(p)
	}
}

// hasUDHI reports whether the PDU has the UDHI bit set in esm_class,
// indicating that short_message is prefixed with a User Data Header.
func hasUDHI(p pdu.Body) bool {
	esm, ok := p.Fields()[pdufield.ESMClass].(*pdufield.Fixed)
	if !ok {
		return false
	}
	return esm.Data&0x40 != 0
}

// mergeKey identifies a concatenated message. The reference number is chosen
// by the sender, so it only identifies a message together with the source
// address (3GPP TS 23.040 section 9.2.3.24.1). The destination address and the
// number of parts keep apart messages of one sender that reuse a reference
// number.
type mergeKey struct {
	source, dest string
	ref, parts   int
}

func newMergeKey(f pdufield.Map, ref, parts int) mergeKey {
	addr := func(ton, npi, a pdufield.Name) string {
		s := ""
		for _, n := range []pdufield.Name{ton, npi, a} {
			if v, ok := f[n]; ok {
				s += v.String() + "/"
			}
		}
		return s
	}
	return mergeKey{
		source: addr(pdufield.SourceAddrTON, pdufield.SourceAddrNPI, pdufield.SourceAddr),
		dest:   addr(pdufield.DestAddrTON, pdufield.DestAddrNPI, pdufield.DestinationAddr),
		ref:    ref,
		parts:  parts,
	}
}

// tryMerge accumulates a single concatenated-SMS part and returns the
// reassembled payload once every part has arrived. It supports both the
// 8-bit (IEI 0x00) and 16-bit (IEI 0x08) reference forms of UDH per
// 3GPP TS 23.040 §9.2.3.24. body is the entire short_message field,
// including the leading UDH length byte.
func (r *Receiver) tryMerge(f pdufield.Map, body []byte) ([]byte, bool) {
	msgID, partsCount, partID, payload, ok := parseConcatUDH(body)
	if !ok {
		return nil, false
	}

	r.mg.Lock()
	key := newMergeKey(f, msgID, partsCount)
	mh, exists := r.mg.mergeHolders[key]
	if !exists {
		mh = &MergeHolder{MessageID: msgID, PartsCount: partsCount}
		r.mg.mergeHolders[key] = mh
	}
	mh.MessageParts = append(mh.MessageParts, &MessagePart{
		PartID: partID,
		Data:   bytes.NewBuffer(payload),
	})
	mh.LastWriteTime = time.Now()
	if len(mh.MessageParts) != mh.PartsCount {
		r.mg.Unlock()
		return nil, false
	}
	parts := mh.MessageParts
	delete(r.mg.mergeHolders, key)
	r.mg.Unlock()

	ordered := make([]*bytes.Buffer, partsCount)
	for _, mp := range parts {
		ordered[mp.PartID-1] = mp.Data
	}
	var buf bytes.Buffer
	for _, b := range ordered {
		if b == nil {
			return nil, false
		}
		buf.Write(b.Bytes())
	}
	return buf.Bytes(), true
}

// parseConcatUDH walks the IE list at the head of body looking for a
// concatenation IE (8- or 16-bit reference). The returned payload is
// body with the entire UDH (length byte + IEs) stripped.
//
// An IE whose part number is not between 1 and the number of parts is ignored,
// as 3GPP TS 23.040 section 9.2.3.24.1 requires. A message of zero parts would
// otherwise never complete, and hold every part sent for it.
func parseConcatUDH(body []byte) (msgID, partsCount, partID int, payload []byte, ok bool) {
	if len(body) < 1 {
		return 0, 0, 0, nil, false
	}
	udhLen := int(body[0])
	if udhLen < 5 || 1+udhLen > len(body) {
		return 0, 0, 0, nil, false
	}
	head := body[1 : 1+udhLen]
	payload = body[1+udhLen:]
	for i := 0; i+2 <= len(head); {
		iei := head[i]
		ielen := int(head[i+1])
		if i+2+ielen > len(head) {
			return 0, 0, 0, nil, false
		}
		ie := head[i+2 : i+2+ielen]
		switch {
		case iei == 0x00 && ielen == 3: // concatenated SMS, 8-bit reference
			msgID, partsCount, partID = int(ie[0]), int(ie[1]), int(ie[2])
		case iei == 0x08 && ielen == 4: // concatenated SMS, 16-bit reference
			msgID, partsCount, partID = int(ie[0])<<8|int(ie[1]), int(ie[2]), int(ie[3])
		}
		if partID >= 1 && partID <= partsCount {
			return msgID, partsCount, partID, payload, true
		}
		i += 2 + ielen
	}
	return 0, 0, 0, nil, false
}

// mergeHoldersLen returns the number of in-flight partial messages.
// Used by tests to verify cleanup and successful-merge eviction.
func (r *Receiver) mergeHoldersLen() int {
	r.mg.Lock()
	defer r.mg.Unlock()
	return len(r.mg.mergeHolders)
}

func (r *Receiver) mergeCleaner() {
	ticker := time.NewTicker(r.MergeCleanupInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			r.mg.Lock()
			for key, mHolder := range r.mg.mergeHolders {
				if time.Since(mHolder.LastWriteTime) > r.MergeInterval {
					delete(r.mg.mergeHolders, key)
				}
			}
			r.mg.Unlock()

		case <-r.chanClose:
			return
		}
	}
}

// Close implements the ClientConn interface.
func (r *Receiver) Close() error {
	r.cl.Lock()
	defer r.cl.Unlock()
	if r.cl.client == nil {
		return ErrNotConnected
	}
	close(r.chanClose)
	return r.cl.Close()
}
