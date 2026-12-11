// Copyright 2015 go-smpp authors. All rights reserved.
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package smpp

import (
	"crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
	"math/rand"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/fiorix/go-smpp/v2/smpp/pdu"
	"github.com/fiorix/go-smpp/v2/smpp/pdu/pdufield"
	"github.com/fiorix/go-smpp/v2/smpp/pdu/pdutext"
	"github.com/fiorix/go-smpp/v2/smpp/pdu/pdutlv"
)

// ErrMaxWindowSize is returned when an operation (such as Submit) violates
// the maximum window size configured for the Transmitter or Transceiver.
var ErrMaxWindowSize = errors.New("reached max window size")

// MaxDestinationAddress is the maximum number of destination addresses allowed
// in the submit_multi operation.
const MaxDestinationAddress = 254

// Transmitter implements an SMPP client transmitter.
type Transmitter struct {
	Addr               string        // Server address in form of host:port.
	User               string        // Username.
	Passwd             string        // Password.
	SystemType         string        // System type, default empty.
	EnquireLink        time.Duration // Enquire link interval, default 10s.
	EnquireLinkTimeout time.Duration // Max time without an EnquireLink response before the connection is considered down.
	RespTimeout        time.Duration // Response timeout, default 1s.
	BindInterval       time.Duration // Bind retry interval. If zero, an exponential backoff is used.
	TLS                *tls.Config   // TLS client settings, optional.
	RateLimiter        RateLimiter   // Rate limiter, optional.
	WindowSize         uint          // Max number of in-flight requests. Zero means unlimited.
	rMutex             sync.Mutex
	r                  *rand.Rand

	cl struct {
		sync.Mutex
		*client
	}

	tx struct {
		count int32
		sync.Mutex
		inflight map[string]chan *tx
	}
}

type tx struct {
	PDU pdu.Body
	Err error
}

// Bind implements the ClientConn interface.
//
// Any commands (e.g. Submit) attempted on a dead connection will
// return ErrNotConnected.
func (t *Transmitter) Bind() <-chan ConnStatus {
	t.r = rand.New(rand.NewSource(time.Now().UnixNano()))
	t.cl.Lock()
	defer t.cl.Unlock()
	if t.cl.client != nil {
		return t.cl.Status
	}
	t.tx.Lock()
	t.tx.inflight = make(map[string]chan *tx)
	t.tx.Unlock()
	c := &client{
		Addr:               t.Addr,
		TLS:                t.TLS,
		Status:             make(chan ConnStatus, 1),
		BindFunc:           t.bindFunc,
		HandlePDU:          func(inbox <-chan pdu.Body) { t.handlePDU(inbox, nil) },
		EnquireLink:        t.EnquireLink,
		EnquireLinkTimeout: t.EnquireLinkTimeout,
		RespTimeout:        t.RespTimeout,
		WindowSize:         t.WindowSize,
		RateLimiter:        t.RateLimiter,
		BindInterval:       t.BindInterval,
	}
	t.cl.client = c
	c.init()
	go c.Bind()
	return c.Status
}

func (t *Transmitter) bindFunc(c Conn) error {
	p := pdu.NewBindTransmitter()
	f := p.Fields()
	f.Set(pdufield.SystemID, t.User)
	f.Set(pdufield.Password, t.Passwd)
	f.Set(pdufield.SystemType, t.SystemType)
	resp, err := bind(c, p)
	if err != nil {
		return err
	}
	if resp.Header().ID != pdu.BindTransmitterRespID {
		return fmt.Errorf("unexpected response for BindTransmitter: %s",
			resp.Header().ID)
	}
	return nil
}

// handlePDU dispatches incoming PDUs to in-flight requesters. The
// HandlerFunc f is only set on a Transceiver, where unsolicited PDUs
// (e.g. deliver_sm) need to be handed to the user.
func (t *Transmitter) handlePDU(inbox <-chan pdu.Body, f HandlerFunc) {
	for {
		p, err := t.cl.read(inbox)
		if err != nil || p == nil {
			break
		}
		key := p.Header().Key()
		t.tx.Lock()
		rc := t.tx.inflight[key]
		t.tx.Unlock()
		if rc != nil {
			select {
			case rc <- &tx{PDU: p}:
			default:
			}
		} else if f != nil {
			f(p)
		}
		switch p.Header().ID {
		case pdu.DeliverSMID:
			t.cl.Write(pdu.NewDeliverSMRespSeq(p.Header().Seq))
		case pdu.DataSMID:
			t.cl.Write(pdu.NewDataSMRespSeq(p.Header().Seq))
		}
	}
	t.tx.Lock()
	for _, rc := range t.tx.inflight {
		// Keep a response that the caller has not read yet.
		select {
		case rc <- &tx{Err: ErrNotConnected}:
		default:
		}
	}
	t.tx.Unlock()
}

// Write sends a PDU to the SMSC. It can be used to send
// arbitrary PDUs such as GenericNACK from within a handler.
func (t *Transmitter) Write(p pdu.Body) error {
	t.cl.Lock()
	defer t.cl.Unlock()
	if t.cl.client == nil {
		return ErrNotConnected
	}
	return t.cl.Write(p)
}

// Close implements the ClientConn interface.
func (t *Transmitter) Close() error {
	t.cl.Lock()
	defer t.cl.Unlock()
	if t.cl.client == nil {
		return ErrNotConnected
	}
	return t.cl.Close()
}

// UnsucessDest contains information about unsuccessful delivery to an address
// when submit multi is used
type UnsucessDest struct {
	AddrTON uint8
	AddrNPI uint8
	Address string
	Error   pdu.Status
}

// newUnsucessDest returns a new UnsucessDest constructed from a UnSme struct
func newUnsucessDest(p pdufield.UnSme) UnsucessDest {
	unDest := UnsucessDest{}
	unDest.AddrTON, _ = p.Ton.Raw().(uint8) // if there is an error default value will be set
	unDest.AddrNPI, _ = p.Npi.Raw().(uint8)
	unDest.Address = string(p.DestAddr.Bytes())
	unDest.Error = pdu.Status(binary.BigEndian.Uint32(p.ErrCode[:]))
	return unDest
}

// ShortMessage configures a short message that can be submitted via
// the Transmitter. When returned from Submit, the ShortMessage
// provides Resp and RespID.
type ShortMessage struct {
	Src     string
	Dst     string
	DstList []string // Destination SME addresses, for submit_multi.
	DLs     []string // Distribution list names, for submit_multi.
	Text    pdutext.Codec
	// Validity is the time-to-live of the message. Encoded as the
	// validity_period PDU field. If zero, the field is omitted.
	Validity time.Duration
	// RelativeValidity, when true, encodes Validity using the SMPP
	// relative format (000000HHMMSS000R) instead of an absolute UTC
	// timestamp.
	RelativeValidity     bool
	Register             pdufield.DeliverySetting
	TLVFields            pdutlv.Fields
	ServiceType          string
	SourceAddrTON        uint8
	SourceAddrNPI        uint8
	DestAddrTON          uint8
	DestAddrNPI          uint8
	ESMClass             uint8
	ProtocolID           uint8
	PriorityFlag         uint8
	ScheduleDeliveryTime string
	ReplaceIfPresentFlag uint8
	SMDefaultMsgID       uint8
	NumberDests          uint8

	resp *smResp
}

type smResp struct {
	sync.Mutex
	p pdu.Body
}

func (sm *ShortMessage) initResp() {
	if sm.resp == nil {
		sm.resp = &smResp{}
	}
}

// Resp returns the response PDU, or nil if not set.
func (sm *ShortMessage) Resp() pdu.Body {
	if sm.resp == nil {
		return nil
	}
	sm.resp.Lock()
	defer sm.resp.Unlock()
	return sm.resp.p
}

// RespID is a shortcut to Resp().Fields()[pdufield.MessageID].
// Returns empty if the response PDU is not available, or does
// not contain the MessageID field.
func (sm *ShortMessage) RespID() string {
	if sm.resp == nil {
		return ""
	}
	sm.resp.Lock()
	defer sm.resp.Unlock()
	if sm.resp.p == nil {
		return ""
	}
	f := sm.resp.p.Fields()[pdufield.MessageID]
	if f == nil {
		return ""
	}
	return f.String()
}

// NumbUnsuccess is a shortcut to Resp().Fields()[pdufield.NoUnsuccess].
// Returns zero and an error if the response PDU is not available, or does
// not contain the NoUnsuccess field.
func (sm *ShortMessage) NumbUnsuccess() (int, error) {
	if sm.resp == nil {
		return 0, errors.New("Response PDU not available")
	}
	sm.resp.Lock()
	defer sm.resp.Unlock()
	if sm.resp.p == nil {
		return 0, errors.New("Response PDU not available")
	}
	f := sm.resp.p.Fields()[pdufield.NoUnsuccess]
	if f == nil {
		return 0, errors.New("Response PDU does not contain NoUnsuccess field")
	}
	i, err := strconv.Atoi(f.String())
	if err != nil {
		return 0, fmt.Errorf("Failed to convert PDU value to string, error: %s", err.Error())
	}
	return i, nil
}

// UnsuccessSmes returns a list with the SME address(es) or/and Distribution List names to
// which submission was unsuccessful and the respective errors, when submit multi is used.
// Returns nil and an error if the response PDU is not available, or does
// not contain the unsuccess_sme field.
func (sm *ShortMessage) UnsuccessSmes() ([]UnsucessDest, error) {
	if sm.resp == nil {
		return nil, errors.New("Response PDU not available")
	}
	sm.resp.Lock()
	defer sm.resp.Unlock()
	if sm.resp.p == nil {
		return nil, errors.New("Response PDU not available")
	}
	f := sm.resp.p.Fields()[pdufield.UnsuccessSme]
	if f == nil {
		return nil, errors.New("Response PDU does not contain UnsuccessSme field")
	}
	usl, ok := f.(*pdufield.UnSmeList)
	if ok {
		var udl []UnsucessDest
		for i := range usl.Data {
			udl = append(udl, newUnsucessDest(usl.Data[i]))
		}
		return udl, nil
	}
	return nil, errors.New("Cannot convert PDU field to UnSmeList")
}

func (t *Transmitter) do(p pdu.Body) (*tx, error) {
	t.cl.Lock()
	notbound := t.cl.client == nil
	t.cl.Unlock()
	if notbound {
		return nil, ErrNotBound
	}
	if t.cl.WindowSize > 0 {
		inflight := uint(atomic.AddInt32(&t.tx.count, 1))
		defer func(t *Transmitter) { atomic.AddInt32(&t.tx.count, -1) }(t)
		if inflight > t.cl.WindowSize {
			return nil, ErrMaxWindowSize
		}
	}
	rc := make(chan *tx, 1)
	key := p.Header().Key()
	t.tx.Lock()
	t.tx.inflight[key] = rc
	t.tx.Unlock()
	defer func() {
		t.tx.Lock()
		delete(t.tx.inflight, key)
		t.tx.Unlock()
	}()
	err := t.cl.Write(p)
	if err != nil {
		return nil, err
	}
	select {
	case resp := <-rc:
		if resp.Err != nil {
			return nil, resp.Err
		}
		return resp, nil
	case <-t.cl.respTimeout():
		return nil, ErrTimeout
	}
}

// Submit sends a short message, updates the given sm with the
// response status, and returns the same sm object.
func (t *Transmitter) Submit(sm *ShortMessage) (*ShortMessage, error) {
	if len(sm.DstList) > 0 || len(sm.DLs) > 0 {
		// if we have a single destination address add it to the list
		if sm.Dst != "" {
			sm.DstList = append(sm.DstList, sm.Dst)
		}
		p := pdu.NewSubmitMulti(sm.TLVFields)
		return t.submitMsgMulti(sm, p, uint8(sm.Text.Type()))
	}
	p := pdu.NewSubmitSM(sm.TLVFields)
	return t.submitMsg(sm, p, uint8(sm.Text.Type()))
}

// SubmitLongMsg sends a long message (more than 140 bytes)
// and returns and updates the given sm with the response status.
// It returns the same sm object.
func (t *Transmitter) SubmitLongMsg(sm *ShortMessage) ([]ShortMessage, error) {
	maxLen := 133 // 140-7 (UDH with 2 byte reference number)
	switch sm.Text.(type) {
	case pdutext.GSM7:
		maxLen = 152 // to avoid an escape character being split between payloads
		break
	case pdutext.GSM7Packed:
		maxLen = 132 // to avoid an escape character being split between payloads
		break
	case pdutext.UCS2:
		maxLen = 132 // to avoid a character being split between payloads
		break
	}
	rawMsg := sm.Text.Encode()
	countParts := int((len(rawMsg)-1)/maxLen) + 1

	parts := make([]ShortMessage, 0, countParts)

	t.rMutex.Lock()
	rn := uint16(t.r.Intn(0xFFFF))
	t.rMutex.Unlock()
	UDHHeader := make([]byte, 7)
	UDHHeader[0] = 0x06              // length of user data header
	UDHHeader[1] = 0x08              // information element identifier, CSMS 16 bit reference number
	UDHHeader[2] = 0x04              // length of remaining header
	UDHHeader[3] = uint8(rn >> 8)    // most significant byte of the reference number
	UDHHeader[4] = uint8(rn)         // least significant byte of the reference number
	UDHHeader[5] = uint8(countParts) // total number of message parts
	for i := 0; i < countParts; i++ {
		UDHHeader[6] = uint8(i + 1) // current message part
		p := pdu.NewSubmitSM(sm.TLVFields)
		f := p.Fields()
		f.Set(pdufield.SourceAddr, sm.Src)
		f.Set(pdufield.DestinationAddr, sm.Dst)
		if i != countParts-1 {
			f.Set(pdufield.ShortMessage, pdutext.Raw(append(UDHHeader, rawMsg[i*maxLen:(i+1)*maxLen]...)))
		} else {
			f.Set(pdufield.ShortMessage, pdutext.Raw(append(UDHHeader, rawMsg[i*maxLen:]...)))
		}
		f.Set(pdufield.RegisteredDelivery, uint8(sm.Register))
		if sm.Validity != time.Duration(0) {
			f.Set(pdufield.ValidityPeriod, convertValidity(sm.Validity, sm.RelativeValidity))
		}
		f.Set(pdufield.ServiceType, sm.ServiceType)
		f.Set(pdufield.SourceAddrTON, sm.SourceAddrTON)
		f.Set(pdufield.SourceAddrNPI, sm.SourceAddrNPI)
		f.Set(pdufield.DestAddrTON, sm.DestAddrTON)
		f.Set(pdufield.DestAddrNPI, sm.DestAddrNPI)
		f.Set(pdufield.ESMClass, 0x40)
		f.Set(pdufield.ProtocolID, sm.ProtocolID)
		f.Set(pdufield.PriorityFlag, sm.PriorityFlag)
		f.Set(pdufield.ScheduleDeliveryTime, sm.ScheduleDeliveryTime)
		f.Set(pdufield.ReplaceIfPresentFlag, sm.ReplaceIfPresentFlag)
		f.Set(pdufield.SMDefaultMsgID, sm.SMDefaultMsgID)
		f.Set(pdufield.DataCoding, uint8(sm.Text.Type()))
		resp, err := t.do(p)
		if err != nil {
			return nil, err
		}
		sm.resp = &smResp{p: resp.PDU}
		if resp.PDU == nil {
			return parts, fmt.Errorf("unexpected empty PDU")
		}
		if id := resp.PDU.Header().ID; id != pdu.SubmitSMRespID {
			return parts, fmt.Errorf("unexpected PDU ID: %s", id)
		}
		if s := resp.PDU.Header().Status; s != 0 {
			return parts, s
		}
		if resp.Err != nil {
			return parts, resp.Err
		}
		parts = append(parts, *sm)
	}
	return parts, nil
}

func (t *Transmitter) submitMsg(sm *ShortMessage, p pdu.Body, dataCoding uint8) (*ShortMessage, error) {
	f := p.Fields()
	f.Set(pdufield.SourceAddr, sm.Src)
	f.Set(pdufield.DestinationAddr, sm.Dst)
	f.Set(pdufield.ShortMessage, sm.Text)
	f.Set(pdufield.RegisteredDelivery, uint8(sm.Register))
	// Check if the message has validity set.
	if sm.Validity != time.Duration(0) {
		f.Set(pdufield.ValidityPeriod, convertValidity(sm.Validity, sm.RelativeValidity))
	}
	f.Set(pdufield.ServiceType, sm.ServiceType)
	f.Set(pdufield.SourceAddrTON, sm.SourceAddrTON)
	f.Set(pdufield.SourceAddrNPI, sm.SourceAddrNPI)
	f.Set(pdufield.DestAddrTON, sm.DestAddrTON)
	f.Set(pdufield.DestAddrNPI, sm.DestAddrNPI)
	f.Set(pdufield.ESMClass, sm.ESMClass)
	f.Set(pdufield.ProtocolID, sm.ProtocolID)
	f.Set(pdufield.PriorityFlag, sm.PriorityFlag)
	f.Set(pdufield.ScheduleDeliveryTime, sm.ScheduleDeliveryTime)
	f.Set(pdufield.ReplaceIfPresentFlag, sm.ReplaceIfPresentFlag)
	f.Set(pdufield.SMDefaultMsgID, sm.SMDefaultMsgID)
	f.Set(pdufield.DataCoding, dataCoding)
	resp, err := t.do(p)
	if err != nil {
		return nil, err
	}
	sm.initResp()
	sm.resp.Lock()
	sm.resp.p = resp.PDU
	sm.resp.Unlock()
	if resp.PDU == nil {
		return nil, fmt.Errorf("unexpected empty PDU")
	}
	if id := resp.PDU.Header().ID; id != pdu.SubmitSMRespID {
		return sm, fmt.Errorf("unexpected PDU ID: %s", id)
	}
	if s := resp.PDU.Header().Status; s != 0 {
		return sm, s
	}
	return sm, resp.Err
}

func (t *Transmitter) submitMsgMulti(sm *ShortMessage, p pdu.Body, dataCoding uint8) (*ShortMessage, error) {
	numberOfDest := len(sm.DstList) + len(sm.DLs) // TODO: Validate numbers and lists according to size
	if numberOfDest > MaxDestinationAddress {
		return nil, fmt.Errorf("Error: Max number of destination addresses allowed is %d, trying to send to %d",
			MaxDestinationAddress, numberOfDest)
	}
	// Put destination addresses and lists inside an byte array
	var bArray []byte
	// destination addresses
	for _, destAddr := range sm.DstList {
		// 1 - SME Address
		bArray = append(bArray, byte(0x01))
		bArray = append(bArray, byte(sm.DestAddrTON))
		bArray = append(bArray, byte(sm.DestAddrNPI))
		bArray = append(bArray, []byte(destAddr)...)
		// null terminator
		bArray = append(bArray, byte(0x00))
	}

	// distribution lists
	for _, destList := range sm.DLs {
		// 2 - Distribution List
		bArray = append(bArray, byte(0x02))
		bArray = append(bArray, []byte(destList)...)
		// null terminator
		bArray = append(bArray, byte(0x00))
	}

	f := p.Fields()
	f.Set(pdufield.SourceAddr, sm.Src)
	f.Set(pdufield.DestinationList, bArray)
	f.Set(pdufield.ShortMessage, sm.Text)
	f.Set(pdufield.NumberDests, uint8(numberOfDest))
	f.Set(pdufield.RegisteredDelivery, uint8(sm.Register))
	// Check if the message has validity set.
	if sm.Validity != time.Duration(0) {
		f.Set(pdufield.ValidityPeriod, convertValidity(sm.Validity, sm.RelativeValidity))
	}
	f.Set(pdufield.ServiceType, sm.ServiceType)
	f.Set(pdufield.SourceAddrTON, sm.SourceAddrTON)
	f.Set(pdufield.SourceAddrNPI, sm.SourceAddrNPI)
	f.Set(pdufield.ESMClass, sm.ESMClass)
	f.Set(pdufield.ProtocolID, sm.ProtocolID)
	f.Set(pdufield.PriorityFlag, sm.PriorityFlag)
	f.Set(pdufield.ScheduleDeliveryTime, sm.ScheduleDeliveryTime)
	f.Set(pdufield.ReplaceIfPresentFlag, sm.ReplaceIfPresentFlag)
	f.Set(pdufield.SMDefaultMsgID, sm.SMDefaultMsgID)
	f.Set(pdufield.DataCoding, dataCoding)
	resp, err := t.do(p)
	if err != nil {
		return nil, err
	}
	sm.initResp()
	sm.resp.Lock()
	sm.resp.p = resp.PDU
	sm.resp.Unlock()
	if resp.PDU == nil {
		return nil, fmt.Errorf("unexpected empty PDU")
	}
	if id := resp.PDU.Header().ID; id != pdu.SubmitMultiRespID {
		return sm, fmt.Errorf("unexpected PDU ID: %s", id)
	}
	if s := resp.PDU.Header().Status; s != 0 {
		return sm, s
	}
	return sm, resp.Err
}

// QueryResp contains the parsed the response of a QuerySM request.
type QueryResp struct {
	MsgID     string
	MsgState  string
	FinalDate string
	ErrCode   uint8
}

// QuerySM queries the delivery status of a message. It requires the
// source address (sender) with TON and NPI and message ID.
func (t *Transmitter) QuerySM(src, msgid string, srcTON, srcNPI uint8) (*QueryResp, error) {
	p := pdu.NewQuerySM()
	f := p.Fields()
	f.Set(pdufield.SourceAddr, src)
	f.Set(pdufield.SourceAddrTON, srcTON)
	f.Set(pdufield.SourceAddrNPI, srcNPI)
	f.Set(pdufield.MessageID, msgid)

	resp, err := t.do(p)
	if err != nil {
		return nil, err
	}
	if id := resp.PDU.Header().ID; id != pdu.QuerySMRespID {
		return nil, fmt.Errorf("unexpected PDU ID: %s", id)
	}
	if s := resp.PDU.Header().Status; s != 0 {
		return nil, s
	}
	f = resp.PDU.Fields()
	ms := f[pdufield.MessageState]
	if ms == nil {
		return nil, fmt.Errorf("no state available")
	}
	qr := &QueryResp{MsgID: msgid}
	switch ms.Bytes()[0] {
	case 0:
		qr.MsgState = "SCHEDULED"
	case 1:
		qr.MsgState = "ENROUTE"
	case 2:
		qr.MsgState = "DELIVERED"
	case 3:
		qr.MsgState = "EXPIRED"
	case 4:
		qr.MsgState = "DELETED"
	case 5:
		qr.MsgState = "UNDELIVERABLE"
	case 6:
		qr.MsgState = "ACCEPTED"
	case 7:
		qr.MsgState = "UNKNOWN"
	case 8:
		qr.MsgState = "REJECTED"
	case 9:
		qr.MsgState = "SKIPPED"
	default:
		qr.MsgState = fmt.Sprintf("UNKNOWN (%d)", ms.Bytes()[0])
	}
	if fd := f[pdufield.FinalDate]; fd != nil {
		qr.FinalDate = fd.String()
	}
	if ec := f[pdufield.ErrorCode]; ec != nil {
		qr.ErrCode = ec.Bytes()[0]
	}
	return qr, nil
}

// CancelSM requests cancellation of a previously submitted message.
// At minimum, sm.Src and msgID must be set. Per SMPP 3.4 §4.9 the
// SMSC may also use sm.Dst (with TON/NPI) and sm.ServiceType to
// disambiguate; pass an empty/zero value when not needed. Returns nil
// on a successful response.
func (t *Transmitter) CancelSM(sm *ShortMessage, msgID string) error {
	p := pdu.NewCancelSM()
	f := p.Fields()
	f.Set(pdufield.ServiceType, sm.ServiceType)
	f.Set(pdufield.MessageID, msgID)
	f.Set(pdufield.SourceAddrTON, sm.SourceAddrTON)
	f.Set(pdufield.SourceAddrNPI, sm.SourceAddrNPI)
	f.Set(pdufield.SourceAddr, sm.Src)
	f.Set(pdufield.DestAddrTON, sm.DestAddrTON)
	f.Set(pdufield.DestAddrNPI, sm.DestAddrNPI)
	f.Set(pdufield.DestinationAddr, sm.Dst)
	resp, err := t.do(p)
	if err != nil {
		return err
	}
	if id := resp.PDU.Header().ID; id != pdu.CancelSMRespID {
		return fmt.Errorf("unexpected PDU ID: %s", id)
	}
	if s := resp.PDU.Header().Status; s != 0 {
		return s
	}
	return nil
}

// ReplaceSM replaces the body of a previously submitted message that
// has not yet been delivered. The replacement uses sm.Text,
// sm.ScheduleDeliveryTime, sm.Validity / sm.RelativeValidity,
// sm.Register and sm.SMDefaultMsgID. Source address fields must match
// the original submission. Returns nil on a successful response.
func (t *Transmitter) ReplaceSM(sm *ShortMessage, msgID string) error {
	p := pdu.NewReplaceSM()
	f := p.Fields()
	f.Set(pdufield.MessageID, msgID)
	f.Set(pdufield.SourceAddrTON, sm.SourceAddrTON)
	f.Set(pdufield.SourceAddrNPI, sm.SourceAddrNPI)
	f.Set(pdufield.SourceAddr, sm.Src)
	f.Set(pdufield.ScheduleDeliveryTime, sm.ScheduleDeliveryTime)
	if sm.Validity != time.Duration(0) {
		f.Set(pdufield.ValidityPeriod, convertValidity(sm.Validity, sm.RelativeValidity))
	} else {
		f.Set(pdufield.ValidityPeriod, "")
	}
	f.Set(pdufield.RegisteredDelivery, uint8(sm.Register))
	f.Set(pdufield.SMDefaultMsgID, sm.SMDefaultMsgID)
	if sm.Text != nil {
		f.Set(pdufield.ShortMessage, sm.Text)
	}
	resp, err := t.do(p)
	if err != nil {
		return err
	}
	if id := resp.PDU.Header().ID; id != pdu.ReplaceSMRespID {
		return fmt.Errorf("unexpected PDU ID: %s", id)
	}
	if s := resp.PDU.Header().Status; s != 0 {
		return s
	}
	return nil
}

// SubmitData sends a data_sm and updates sm with the response. Unlike
// submit_sm, data_sm carries no inline short_message; the body must be
// supplied via the message_payload TLV
// (sm.TLVFields[pdutlv.TagMessagePayload]) when needed. Useful for
// payloads larger than 254 octets without UDH segmentation, on SMSCs
// that support it.
func (t *Transmitter) SubmitData(sm *ShortMessage) (*ShortMessage, error) {
	p := pdu.NewDataSM(sm.TLVFields)
	f := p.Fields()
	f.Set(pdufield.ServiceType, sm.ServiceType)
	f.Set(pdufield.SourceAddrTON, sm.SourceAddrTON)
	f.Set(pdufield.SourceAddrNPI, sm.SourceAddrNPI)
	f.Set(pdufield.SourceAddr, sm.Src)
	f.Set(pdufield.DestAddrTON, sm.DestAddrTON)
	f.Set(pdufield.DestAddrNPI, sm.DestAddrNPI)
	f.Set(pdufield.DestinationAddr, sm.Dst)
	f.Set(pdufield.ESMClass, sm.ESMClass)
	f.Set(pdufield.RegisteredDelivery, uint8(sm.Register))
	if sm.Text != nil {
		f.Set(pdufield.DataCoding, uint8(sm.Text.Type()))
	}
	resp, err := t.do(p)
	if err != nil {
		return nil, err
	}
	sm.initResp()
	sm.resp.Lock()
	sm.resp.p = resp.PDU
	sm.resp.Unlock()
	if resp.PDU == nil {
		return nil, fmt.Errorf("unexpected empty PDU")
	}
	if id := resp.PDU.Header().ID; id != pdu.DataSMRespID {
		return sm, fmt.Errorf("unexpected PDU ID: %s", id)
	}
	if s := resp.PDU.Header().Status; s != 0 {
		return sm, s
	}
	return sm, resp.Err
}

func convertValidity(d time.Duration, relative bool) string {
	if relative {
		// Relative time format YYMMDDhhmmsstnnp, see SMPP3.4 spec 7.1.1.
		total := int(d.Seconds())
		days := total / 86400
		total %= 86400
		hours := total / 3600
		total %= 3600
		minutes := total / 60
		seconds := total % 60
		return fmt.Sprintf("%02d%02d%02d%02d%02d%02d000R", 0, 0, days, hours, minutes, seconds)
	}
	validity := time.Now().UTC().Add(d)
	// Absolute time format YYMMDDhhmmsstnnp, see SMPP3.4 spec 7.1.1.
	return validity.Format("060102150405") + "000+"
}
