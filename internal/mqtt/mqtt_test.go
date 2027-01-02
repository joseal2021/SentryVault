package mqtt

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"net"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"sentryvault/internal/config"
	"sentryvault/internal/gadget"
	"sentryvault/internal/logging"
	"sentryvault/internal/notify"
	"sentryvault/internal/state"
	"sentryvault/internal/storage"
	"sentryvault/internal/syncer"
	"sentryvault/internal/uploader"
	"sentryvault/internal/wifi"
)

type recordedPublish struct {
	Topic   string
	Payload string
	Retain  bool
}

type mockMQTTBroker struct {
	ln       net.Listener
	wantUser string
	wantPass string

	mu        sync.Mutex
	published []recordedPublish
	conns     []net.Conn
}

func startMockBroker(t *testing.T, wantUser, wantPass string) *mockMQTTBroker {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen mock mqtt broker: %v", err)
	}
	b := &mockMQTTBroker{
		ln:       ln,
		wantUser: wantUser,
		wantPass: wantPass,
	}
	go b.acceptLoop()
	t.Cleanup(func() {
		_ = ln.Close()
		b.mu.Lock()
		for _, c := range b.conns {
			_ = c.Close()
		}
		b.mu.Unlock()
	})
	return b
}

func (b *mockMQTTBroker) Addr() string {
	return "tcp://" + b.ln.Addr().String()
}

func (b *mockMQTTBroker) acceptLoop() {
	for {
		conn, err := b.ln.Accept()
		if err != nil {
			return
		}
		b.mu.Lock()
		b.conns = append(b.conns, conn)
		b.mu.Unlock()
		go b.handleConn(conn)
	}
}

func readUTF8(buf []byte, pos int) (string, int, bool) {
	if pos+2 > len(buf) {
		return "", pos, false
	}
	n := int(binary.BigEndian.Uint16(buf[pos : pos+2]))
	pos += 2
	if pos+n > len(buf) {
		return "", pos, false
	}
	return string(buf[pos : pos+n]), pos + n, true
}

func (b *mockMQTTBroker) handleConn(conn net.Conn) {
	defer conn.Close()
	r := bufio.NewReader(conn)
	for {
		pktType, flags, body, err := readPacket(r)
		if err != nil {
			return
		}
		switch pktType {
		case pktConnect:
			rc := byte(0)
			if b.wantUser != "" || b.wantPass != "" {
				// Parse protocol name, level, connect flags, keepalive, clientID, optional will, user, pass
				_, pos, ok := readUTF8(body, 0)
				if !ok || pos+4 > len(body) {
					rc = 4
				} else {
					cflags := body[pos+1]
					pos += 4 // level + flags + keepalive(2)
					_, pos, ok = readUTF8(body, pos) // clientID
					if ok && (cflags&0x04) != 0 {    // will flag
						_, pos, ok = readUTF8(body, pos) // will topic
						if ok {
							_, pos, ok = readUTF8(body, pos) // will payload
						}
					}
					var gotUser, gotPass string
					if ok && (cflags&0x80) != 0 {
						gotUser, pos, ok = readUTF8(body, pos)
					}
					if ok && (cflags&0x40) != 0 {
						gotPass, _, ok = readUTF8(body, pos)
					}
					if !ok || gotUser != b.wantUser || gotPass != b.wantPass {
						rc = 4
					}
				}
			}
			_, _ = conn.Write([]byte{pktConnAck << 4, 2, 0, rc})
			if rc != 0 {
				return
			}
		case pktPublish:
			topic, payload, pktID, qos, err := parsePublish(flags, body)
			if err == nil {
				b.mu.Lock()
				b.published = append(b.published, recordedPublish{
					Topic:   topic,
					Payload: string(payload),
					Retain:  (flags & 0x01) != 0,
				})
				b.mu.Unlock()
				if qos == 1 {
					_, _ = conn.Write([]byte{pktPubAck << 4, 2, byte(pktID >> 8), byte(pktID)})
				}
			}
		case pktSubscribe:
			if len(body) >= 2 {
				pktID := binary.BigEndian.Uint16(body[0:2])
				// Return SUBACK with QoS 0 granted for up to 2 topics
				_, _ = conn.Write([]byte{pktSubAck << 4, 4, byte(pktID >> 8), byte(pktID), 0, 0})
			}
		case pktPingReq:
			_, _ = conn.Write([]byte{pktPingResp << 4, 0})
		case pktDisconnect:
			return
		}
	}
}

func (b *mockMQTTBroker) SendToClients(topic, payload string) {
	pkt := buildPublishPacket(topic, []byte(payload), false)
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, c := range b.conns {
		_, _ = c.Write(pkt)
	}
}

func (b *mockMQTTBroker) PublishedSnapshot() []recordedPublish {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]recordedPublish, len(b.published))
	copy(out, b.published)
	return out
}

func TestMQTTClientHandshakeAndAuthRefusal(t *testing.T) {
	broker := startMockBroker(t, "ha_user", "secret123")

	err := TestBrokerConnection(context.Background(), config.MQTTConfig{
		BrokerURL: broker.Addr(),
		Username:  "ha_user",
		Password:  "secret123",
	})
	if err != nil {
		t.Fatalf("expected valid MQTT auth to succeed, got: %v", err)
	}

	err = TestBrokerConnection(context.Background(), config.MQTTConfig{
		BrokerURL: broker.Addr(),
		Username:  "ha_user",
		Password:  "wrong-pass",
	})
	if err == nil || !strings.Contains(err.Error(), "bad username or password") {
		t.Fatalf("expected bad username/password error, got: %v", err)
	}
}

func TestMQTTBridgeDiscoveryTelemetryAndCommands(t *testing.T) {
	broker := startMockBroker(t, "tesla", "vault")
	dir := t.TempDir()
	defaults := config.DefaultConfig(dir)
	defaults.Device.MockMode = true
	defaults.Device.Name = "Garage Pi"
	defaults.MQTT = config.MQTTConfig{
		Enabled:         true,
		BrokerURL:       broker.Addr(),
		Username:        "tesla",
		Password:        "vault",
		TopicPrefix:     "sentryvault",
		DiscoveryPrefix: "homeassistant",
		PublishSec:      5,
	}

	store, err := config.NewStore(filepath.Join(dir, "config.json"), defaults)
	if err != nil {
		t.Fatal(err)
	}
	ledger, err := state.NewLedger(filepath.Join(dir, "ledger.json"))
	if err != nil {
		t.Fatal(err)
	}
	_ = ledger.UpsertEvent(state.EventRecord{
		Key:        "SentryClips/2026-12-30_12-00-00",
		FolderType: "SentryClips",
		EventTime:  time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC),
		City:       "San Jose",
		Street:     "Santana Row",
		Reason:     "sentry_aware_object_detection",
	})

	logger := logging.NewRingLogger(50, io.Discard)
	eng := syncer.NewEngine(
		store,
		ledger,
		gadget.NewMockController("mock"),
		storage.NewMockMounter(filepath.Join(dir, "media")),
		wifi.NewMockMonitor("HomeWiFi"),
		uploader.NewMockUploader(filepath.Join(dir, "backups")),
		notify.NewDispatcher(nil),
		logger,
	)

	bridge := NewBridge(store, ledger, eng, logger, "v0.4.16-test")
	eng.SetMQTTStatusFunc(bridge.Status)

	ctx, cancel := context.WithCancel(context.Background())
	bridge.Start(ctx)

	// Wait until bridge connects and publishes discovery + state
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		pubs := broker.PublishedSnapshot()
		if len(pubs) >= 16 { // 1 availability + 13 discovery + 1 state + 1 auto_sync
			break
		}
		time.Sleep(30 * time.Millisecond)
	}

	conn, lastErr := bridge.Status()
	if !conn || lastErr != "" {
		t.Fatalf("expected MQTT bridge connected without error, got connected=%v err=%q", conn, lastErr)
	}

	pubs := broker.PublishedSnapshot()
	discCount := 0
	var gotState map[string]any
	gotOnline := false
	for _, p := range pubs {
		if p.Topic == "sentryvault/availability" && p.Payload == "online" && p.Retain {
			gotOnline = true
		}
		if strings.HasPrefix(p.Topic, "homeassistant/") && strings.HasSuffix(p.Topic, "/config") && p.Retain {
			discCount++
		}
		if p.Topic == "sentryvault/state" {
			_ = json.Unmarshal([]byte(p.Payload), &gotState)
		}
	}
	if !gotOnline {
		t.Fatalf("expected retained online availability publish, got %+v", pubs)
	}
	if discCount != 13 {
		t.Fatalf("expected 13 Home Assistant auto-discovery configs, got %d", discCount)
	}
	if gotState == nil || gotState["last_sentry_loc"] != "Santana Row, San Jose" {
		t.Fatalf("expected telemetry state with last_sentry_loc, got %+v", gotState)
	}

	// Simulate Home Assistant toggling Auto-Sync switch OFF
	broker.SendToClients("sentryvault/cmd/auto_sync", "OFF")
	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if eng.Snapshot().Paused {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if !eng.Snapshot().Paused {
		t.Fatalf("expected MQTT auto_sync OFF command to pause engine")
	}

	// Cancel context -> bridge should publish retained "offline" availability
	cancel()
	deadline = time.Now().Add(3 * time.Second)
	sawOffline := false
	for time.Now().Before(deadline) {
		for _, p := range broker.PublishedSnapshot() {
			if p.Topic == "sentryvault/availability" && p.Payload == "offline" {
				sawOffline = true
				break
			}
		}
		if sawOffline {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if !sawOffline {
		t.Fatalf("expected graceful offline availability publish on context cancel")
	}
}
