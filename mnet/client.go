package mnet

import (
	"math/rand"
	"net"
	"sync"
	"time"

	"github.com/Hucaru/Valhalla/common/opcode"
	"github.com/Hucaru/Valhalla/constant"
	"github.com/Hucaru/Valhalla/mpacket"
	"github.com/zhyonc/msnet"
)

const clientAliveSeconds = 30

type Client interface {
	MConn

	GetLogedIn() bool
	SetLogedIn(bool)
	GetAccountID() int32
	SetAccountID(int32)
	GetGender() byte
	SetGender(byte)
	GetWorldID() byte
	SetWorldID(byte)
	GetChannelID() byte
	SetChannelID(byte)
	GetAdminLevel() int
	SetAdminLevel(int)
	GetHWID() string
	SetHWID(string)
	GetCashShopStorage() interface{}
	SetCashShopStorage(interface{})
	OnAliveAck()
	StartAliveLoop()
}

type client struct {
	baseConn
	socket        msnet.CClientSocket
	aliveLoopOnce sync.Once

	logedIn    bool
	accountID  int32
	gender     byte
	worldID    byte
	channelID  byte
	adminLevel int
	hwid       string
	csStorage  interface{}
}

func NewClient(conn net.Conn, eRecv chan *Event, queueSize int, keySend, keyRecv [4]byte, latency, jitter int) *client {
	c := &client{}
	c.Conn = conn

	c.eSend = make(chan mpacket.Packet, queueSize)
	c.eRecv = eRecv
	c.latency = latency
	c.jitter = jitter
	c.socket = msnet.NewCClientSocket(c, conn, ivOrNil(keyRecv), ivOrNil(keySend))

	return c
}

func ivOrNil(iv [4]byte) []byte {
	if iv == [4]byte{} {
		return nil
	}
	return iv[:]
}

func (c *client) Reader() {
	c.eRecv <- &Event{Type: MEClientConnected, Conn: c, Time: time.Now().UnixMilli()}
	c.socket.OnRead()
}

func (c *client) Writer() {}

func (c *client) Send(p mpacket.Packet) {
	if c.closed || len(p) <= 4 {
		return
	}

	if c.latency > 0 {
		delay := c.latency
		if c.jitter > 0 {
			delay += rand.Intn(c.jitter)
		}
		time.Sleep(time.Duration(delay) * time.Millisecond)
	}

	c.socket.SendPacket(msnet.NewCOutPacket([]byte(p[4:])))
}

func (c *client) Close() error {
	c.Cleanup()
	c.socket.Close()
	return nil
}

func (c *client) DebugInPacketLog(id int32, iPacket msnet.CInPacket) {}

func (c *client) DebugOutPacketLog(id int32, oPacket msnet.COutPacket) {}

func (c *client) NewConnectPacket(region msnet.Region, version uint16, minorVersion string, recvIV []byte, sendIV []byte) msnet.COutPacket {
	return nil
}

func (c *client) ProcessPacket(_ msnet.CClientSocket, iPacket msnet.CInPacket) {
	p := mpacket.Packet(iPacket.DecodeBuffer(iPacket.GetRemain()))
	c.eRecv <- &Event{Type: MEClientPacket, Conn: c, Packet: p, Time: time.Now().UnixMilli()}
}

func (c *client) SocketClose(id int32) {
	c.Cleanup()
	c.eRecv <- &Event{Type: MEClientDisconnect, Conn: c, Time: time.Now().UnixMilli()}
}

func (c *client) OnConnect() {
	c.socket.OnConnect()
}

func (c *client) OnAliveAck() {
	c.socket.OnAliveAck()
}

func (c *client) StartAliveLoop() {
	c.aliveLoopOnce.Do(func() {
		go c.socket.LoopAliveAck(clientAliveSeconds * 2)
		go c.socket.LoopAliveReq(clientAliveSeconds, uint16(opcode.SendPing))
	})
}

func init() {
	msnet.New(&msnet.Setting{
		LocaleRegion:   msnet.GMS,
		MSRegion:       msnet.GMS,
		MSVersion:      uint16(constant.MapleVersion),
		MSMinorVersion: "",
		RecvCipherType: msnet.AESCipher,
		SendCipherType: msnet.AESCipher,
	})
}

func (c *client) GetLogedIn() bool {
	return c.logedIn
}

func (c *client) SetLogedIn(logedIn bool) {
	c.logedIn = logedIn
}

func (c *client) GetAccountID() int32 {
	return c.accountID
}

func (c *client) SetAccountID(accountID int32) {
	c.accountID = accountID
}

func (c *client) GetGender() byte {
	return c.gender
}

func (c *client) SetGender(gender byte) {
	c.gender = gender
}

func (c *client) GetWorldID() byte {
	return c.worldID
}

func (c *client) SetWorldID(id byte) {
	c.worldID = id
}

func (c *client) GetChannelID() byte {
	return c.channelID
}

func (c *client) SetChannelID(id byte) {
	c.channelID = id
}

func (c *client) GetAdminLevel() int {
	return c.adminLevel
}

func (c *client) SetAdminLevel(level int) {
	c.adminLevel = level
}

func (c *client) GetHWID() string {
	return c.hwid
}

func (c *client) SetHWID(hwid string) {
	c.hwid = hwid
}

func (c *client) GetCashShopStorage() interface{} {
	return c.csStorage
}

func (c *client) SetCashShopStorage(storage interface{}) {
	c.csStorage = storage
}
