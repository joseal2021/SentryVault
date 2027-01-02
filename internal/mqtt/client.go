package mqtt

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"strings"
	"sync"
	"time"

	"sentryvault/internal/config"
)

// MQTT 3.1.1 control packet types (high 4 bits of byte 0).
const (
	pktConnect     byte = 1
	pktConnAck     byte = 2
	pktPublish     byte = 3
	pktPubAck      byte = 4
	pktSubscribe   byte = 8
	pktSubAck      byte = 9
	pktPingReq     byte = 12
	pktPingResp    byte = 13
	pktDisconnect  byte = 14
)

type connectOpts struct {
	BrokerURL    string
	ClientID     string
	Username     string
	Password     string
	WillTopic    string
	WillPayload  string
	WillRetain   bool
	KeepAliveSec uint16
}

// Client is a lightweight, zero-dependency pure-Go MQTT 3.1.1 client.
type Client struct {
	conn   net.Conn
	reader *bufio.Reader
	wmu    sync.Mutex
	closed bool
}

func parseBrokerAddr(raw string) (addr string, useTLS bool, serverName string, err error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", false, "", errors.New("mqtt broker_url is required")
	}
	if !strings.Contains(raw, "://") {
		raw = "tcp://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", false, "", fmt.Errorf("invalid mqtt broker_url: %w", err)
	}
	scheme := strings.ToLower(u.Scheme)
	switch scheme {
	case "tcp", "mqtt":
		useTLS = false
	case "tls", "ssl", "mqtts":
		useTLS = true
	default:
		return "", false, "", fmt.Errorf("unsupported mqtt scheme %q (use tcp:// or tls://)", u.Scheme)
	}
	host := u.Hostname()
	if host == "" {
		return "", false, "", errors.New("mqtt broker_url missing host")
	}
	port := u.Port()
	if port == "" {
		if useTLS {
			port = "8883"
		} else {
			port = "1883"
		}
	}
	return net.JoinHostPort(host, port), useTLS, host, nil
}

func dialMQTT(ctx context.Context, opts connectOpts) (*Client, error) {
	addr, useTLS, serverName, err := parseBrokerAddr(opts.BrokerURL)
	if err != nil {
		return nil, err
	}
	if opts.KeepAliveSec == 0 {
		opts.KeepAliveSec = 60
	}
	if opts.ClientID == "" {
		opts.ClientID = "sentryvault"
	}

	dialer := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
	var conn net.Conn
	if useTLS {
		tlsDialer := &tls.Dialer{
			NetDialer: dialer,
			Config:    &tls.Config{ServerName: serverName, MinVersion: tls.VersionTLS12},
		}
		conn, err = tlsDialer.DialContext(ctx, "tcp", addr)
	} else {
		conn, err = dialer.DialContext(ctx, "tcp", addr)
	}
	if err != nil {
		return nil, fmt.Errorf("connect mqtt broker %s: %w", addr, err)
	}

	c := &Client{
		conn:   conn,
		reader: bufio.NewReaderSize(conn, 8192),
	}

	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	pkt := buildConnectPacket(opts)
	if err := c.writeRaw(pkt); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("send mqtt CONNECT: %w", err)
	}

	pktType, _, body, err := readPacket(c.reader)
	if err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("read mqtt CONNACK: %w", err)
	}
	if pktType != pktConnAck || len(body) < 2 {
		_ = conn.Close()
		return nil, fmt.Errorf("unexpected mqtt handshake response (type=%d)", pktType)
	}
	if rc := body[1]; rc != 0 {
		_ = conn.Close()
		return nil, fmt.Errorf("mqtt broker refused connection: %s (code %d)", connAckErrorString(rc), rc)
	}

	// Clear handshake deadline for steady-state streaming
	_ = conn.SetDeadline(time.Time{})
	return c, nil
}

func connAckErrorString(rc byte) string {
	switch rc {
	case 1:
		return "unacceptable protocol version"
	case 2:
		return "identifier rejected"
	case 3:
		return "server unavailable"
	case 4:
		return "bad username or password"
	case 5:
		return "not authorized"
	default:
		return "connection refused"
	}
}

// TestBrokerConnection verifies TCP/TLS reachability and MQTT 3.1.1 authentication cleanly.
func TestBrokerConnection(ctx context.Context, cfg config.MQTTConfig) error {
	testCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	c, err := dialMQTT(testCtx, connectOpts{
		BrokerURL:    cfg.BrokerURL,
		ClientID:     fmt.Sprintf("sentryvault-test-%d", time.Now().UnixNano()%100000),
		Username:     cfg.Username,
		Password:     cfg.Password,
		KeepAliveSec: 15,
	})
	if err != nil {
		return err
	}
	_ = c.Disconnect()
	return nil
}

func (c *Client) Publish(topic string, payload []byte, retain bool) error {
	return c.writeRaw(buildPublishPacket(topic, payload, retain))
}

func (c *Client) Subscribe(packetID uint16, topics ...string) error {
	return c.writeRaw(buildSubscribePacket(packetID, topics))
}

func (c *Client) Ping() error {
	return c.writeRaw([]byte{pktPingReq << 4, 0})
}

func (c *Client) PubAck(packetID uint16) error {
	return c.writeRaw([]byte{pktPubAck << 4, 2, byte(packetID >> 8), byte(packetID)})
}

func (c *Client) Disconnect() error {
	c.wmu.Lock()
	if c.closed {
		c.wmu.Unlock()
		return nil
	}
	c.closed = true
	_ = c.conn.SetWriteDeadline(time.Now().Add(2 * time.Second))
	_, _ = c.conn.Write([]byte{pktDisconnect << 4, 0})
	err := c.conn.Close()
	c.wmu.Unlock()
	return err
}

func (c *Client) Close() error {
	c.wmu.Lock()
	if c.closed {
		c.wmu.Unlock()
		return nil
	}
	c.closed = true
	err := c.conn.Close()
	c.wmu.Unlock()
	return err
}

func (c *Client) writeRaw(p []byte) error {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	if c.closed {
		return errors.New("mqtt connection closed")
	}
	_ = c.conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
	_, err := c.conn.Write(p)
	return err
}

func encodeUTF8String(buf *bytes.Buffer, s string) {
	b := []byte(s)
	_ = binary.Write(buf, binary.BigEndian, uint16(len(b)))
	buf.Write(b)
}

func encodeRemainingLength(n int) []byte {
	var out []byte
	for {
		b := byte(n % 128)
		n /= 128
		if n > 0 {
			b |= 0x80
		}
		out = append(out, b)
		if n == 0 {
			break
		}
	}
	return out
}

func readRemainingLength(r io.ByteReader) (int, error) {
	mult := 1
	val := 0
	for i := 0; i < 4; i++ {
		b, err := r.ReadByte()
		if err != nil {
			return 0, err
		}
		val += int(b&0x7f) * mult
		if (b & 0x80) == 0 {
			return val, nil
		}
		mult *= 128
	}
	return 0, errors.New("malformed mqtt remaining length")
}

func framePacket(fixedHeader byte, body []byte) []byte {
	rem := encodeRemainingLength(len(body))
	out := make([]byte, 0, 1+len(rem)+len(body))
	out = append(out, fixedHeader)
	out = append(out, rem...)
	out = append(out, body...)
	return out
}

func buildConnectPacket(opts connectOpts) []byte {
	var body bytes.Buffer
	// Protocol Name "MQTT" + Level 4 (3.1.1)
	encodeUTF8String(&body, "MQTT")
	body.WriteByte(4)

	var flags byte = 0x02 // Clean Session
	if opts.WillTopic != "" {
		flags |= 0x04 // Will Flag
		if opts.WillRetain {
			flags |= 0x20
		}
	}
	if opts.Username != "" {
		flags |= 0x80
		if opts.Password != "" {
			flags |= 0x40
		}
	}
	body.WriteByte(flags)
	_ = binary.Write(&body, binary.BigEndian, opts.KeepAliveSec)

	// Payload: ClientID, [WillTopic, WillPayload], [Username], [Password]
	encodeUTF8String(&body, opts.ClientID)
	if opts.WillTopic != "" {
		encodeUTF8String(&body, opts.WillTopic)
		encodeUTF8String(&body, opts.WillPayload)
	}
	if opts.Username != "" {
		encodeUTF8String(&body, opts.Username)
		if opts.Password != "" {
			encodeUTF8String(&body, opts.Password)
		}
	}
	return framePacket(pktConnect<<4, body.Bytes())
}

func buildPublishPacket(topic string, payload []byte, retain bool) []byte {
	var body bytes.Buffer
	encodeUTF8String(&body, topic)
	body.Write(payload)
	hdr := pktPublish << 4
	if retain {
		hdr |= 0x01
	}
	return framePacket(hdr, body.Bytes())
}

func buildSubscribePacket(packetID uint16, topics []string) []byte {
	var body bytes.Buffer
	_ = binary.Write(&body, binary.BigEndian, packetID)
	for _, t := range topics {
		encodeUTF8String(&body, t)
		body.WriteByte(0) // QoS 0
	}
	return framePacket((pktSubscribe<<4)|0x02, body.Bytes())
}

func readPacket(r *bufio.Reader) (pktType byte, flags byte, body []byte, err error) {
	hdr, err := r.ReadByte()
	if err != nil {
		return 0, 0, nil, err
	}
	pktType = hdr >> 4
	flags = hdr & 0x0f
	remLen, err := readRemainingLength(r)
	if err != nil {
		return 0, 0, nil, err
	}
	if remLen > 2*1024*1024 {
		return 0, 0, nil, errors.New("mqtt packet exceeds 2 MiB limit")
	}
	body = make([]byte, remLen)
	if _, err := io.ReadFull(r, body); err != nil {
		return 0, 0, nil, err
	}
	return pktType, flags, body, nil
}

func parsePublish(flags byte, body []byte) (topic string, payload []byte, packetID uint16, qos byte, err error) {
	if len(body) < 2 {
		return "", nil, 0, 0, errors.New("truncated publish packet")
	}
	tLen := int(binary.BigEndian.Uint16(body[0:2]))
	if 2+tLen > len(body) {
		return "", nil, 0, 0, errors.New("truncated publish topic")
	}
	topic = string(body[2 : 2+tLen])
	pos := 2 + tLen
	qos = (flags >> 1) & 0x03
	if qos > 0 {
		if pos+2 > len(body) {
			return "", nil, 0, qos, errors.New("truncated publish packet id")
		}
		packetID = binary.BigEndian.Uint16(body[pos : pos+2])
		pos += 2
	}
	return topic, body[pos:], packetID, qos, nil
}
