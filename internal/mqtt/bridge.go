package mqtt

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"

	"sentryvault/internal/config"
	"sentryvault/internal/logging"
	"sentryvault/internal/state"
	"sentryvault/internal/storage"
	"sentryvault/internal/syncer"
)

// Bridge publishes live SentryVault telemetry and Home Assistant MQTT Auto-Discovery
// configs over MQTT 3.1.1, and listens for Sync Now / Auto-Sync Pause commands.
type Bridge struct {
	store   *config.Store
	ledger  *state.Ledger
	engine  *syncer.Engine
	logger  *logging.RingLogger
	version string

	mu        sync.RWMutex
	connected bool
	lastErr   string
}

func NewBridge(store *config.Store, ledger *state.Ledger, engine *syncer.Engine, logger *logging.RingLogger, version string) *Bridge {
	if version == "" {
		version = "dev"
	}
	return &Bridge{
		store:   store,
		ledger:  ledger,
		engine:  engine,
		logger:  logger,
		version: version,
	}
}

func (b *Bridge) Status() (bool, string) {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.connected, b.lastErr
}

func (b *Bridge) setStatus(connected bool, errMsg string) {
	b.mu.Lock()
	b.connected = connected
	b.lastErr = errMsg
	b.mu.Unlock()
}

// Start runs the background Home Assistant MQTT bridge until ctx is cancelled.
// Automatically reconnects on broker drop or whenever MQTT settings are updated.
func (b *Bridge) Start(ctx context.Context) {
	go b.runLoop(ctx)
}

func (b *Bridge) runLoop(ctx context.Context) {
	backoff := 5 * time.Second
	for {
		select {
		case <-ctx.Done():
			b.setStatus(false, "")
			return
		default:
		}

		cfg := b.store.Get()
		if !cfg.MQTT.Enabled || strings.TrimSpace(cfg.MQTT.BrokerURL) == "" {
			b.setStatus(false, "")
			if !sleepWithContext(ctx, 3*time.Second) {
				return
			}
			continue
		}

		err := b.runSession(ctx, cfg)
		if ctx.Err() != nil {
			b.setStatus(false, "")
			return
		}
		if err != nil {
			b.setStatus(false, err.Error())
			if b.logger != nil {
				b.logger.Warn("mqtt", "MQTT session ended (%v) — retrying in %s", err, backoff)
			}
		} else {
			backoff = 5 * time.Second
			continue
		}

		if !sleepWithContext(ctx, backoff) {
			return
		}
		if backoff < 60*time.Second {
			backoff *= 2
		}
	}
}

var nonTopicSlugRe = regexp.MustCompile(`[^a-zA-Z0-9_-]+`)

func sanitizeTopicSlug(raw, fallback string) string {
	s := strings.Trim(nonTopicSlugRe.ReplaceAllString(strings.ToLower(strings.TrimSpace(raw)), "_"), "_-")
	if s == "" {
		return fallback
	}
	return s
}

func (b *Bridge) runSession(ctx context.Context, initialCfg config.Config) error {
	mcfg := initialCfg.MQTT
	prefix := strings.Trim(strings.TrimSpace(mcfg.TopicPrefix), "/")
	if prefix == "" {
		prefix = "sentryvault"
	}
	discPrefix := strings.Trim(strings.TrimSpace(mcfg.DiscoveryPrefix), "/")
	if discPrefix == "" {
		discPrefix = "homeassistant"
	}
	devID := sanitizeTopicSlug(initialCfg.Device.Name, "sentryvault")
	availTopic := prefix + "/availability"
	stateTopic := prefix + "/state"
	autoSyncStateTopic := prefix + "/state/auto_sync"
	cmdSyncTopic := prefix + "/cmd/sync"
	cmdAutoSyncTopic := prefix + "/cmd/auto_sync"

	client, err := dialMQTT(ctx, connectOpts{
		BrokerURL:    mcfg.BrokerURL,
		ClientID:     devID + "-" + fmt.Sprintf("%d", time.Now().Unix()%10000),
		Username:     mcfg.Username,
		Password:     mcfg.Password,
		WillTopic:    availTopic,
		WillPayload:  "offline",
		WillRetain:   true,
		KeepAliveSec: 60,
	})
	if err != nil {
		return err
	}
	defer func() {
		_ = client.Publish(availTopic, []byte("offline"), true)
		_ = client.Disconnect()
	}()

	b.setStatus(true, "")
	if b.logger != nil {
		b.logger.Info("mqtt", "Connected to Home Assistant MQTT broker %s (prefix=%s)", mcfg.BrokerURL, prefix)
	}

	// Publish online availability + all Home Assistant auto-discovery definitions
	if err := client.Publish(availTopic, []byte("online"), true); err != nil {
		return err
	}
	if err := b.publishDiscoveryConfigs(client, initialCfg.Device.Name, devID, discPrefix, prefix); err != nil {
		return err
	}
	if err := client.Subscribe(1, cmdSyncTopic, cmdAutoSyncTopic); err != nil {
		return err
	}
	if err := b.publishState(client, stateTopic, autoSyncStateTopic); err != nil {
		return err
	}

	readErrCh := make(chan error, 1)
	go func() {
		for {
			pktType, flags, body, err := readPacket(client.reader)
			if err != nil {
				readErrCh <- err
				return
			}
			if pktType == pktPublish {
				topic, payload, pktID, qos, pErr := parsePublish(flags, body)
				if pErr != nil {
					continue
				}
				if qos == 1 {
					_ = client.PubAck(pktID)
				}
				b.handleCommand(client, topic, strings.TrimSpace(string(payload)), cmdSyncTopic, cmdAutoSyncTopic, stateTopic, autoSyncStateTopic)
			}
		}
	}()

	pubInterval := time.Duration(mcfg.PublishSec) * time.Second
	if pubInterval < 5*time.Second {
		pubInterval = 30 * time.Second
	}
	pubTicker := time.NewTicker(pubInterval)
	defer pubTicker.Stop()
	pingTicker := time.NewTicker(30 * time.Second)
	defer pingTicker.Stop()
	cfgTicker := time.NewTicker(5 * time.Second)
	defer cfgTicker.Stop()

	for {
		select {
		case <-ctx.Done():
			return nil
		case err := <-readErrCh:
			return err
		case <-pingTicker.C:
			if err := client.Ping(); err != nil {
				return err
			}
		case <-pubTicker.C:
			if err := b.publishState(client, stateTopic, autoSyncStateTopic); err != nil {
				return err
			}
		case <-cfgTicker.C:
			cur := b.store.Get()
			if cur.MQTT != initialCfg.MQTT || cur.Device.Name != initialCfg.Device.Name {
				// Config changed via dashboard — cycle cleanly so new broker/prefix/name take effect
				return nil
			}
		}
	}
}

func (b *Bridge) handleCommand(client *Client, topic, payload, cmdSyncTopic, cmdAutoSyncTopic, stateTopic, autoSyncStateTopic string) {
	switch topic {
	case cmdSyncTopic:
		if b.logger != nil {
			b.logger.Info("mqtt", "Received Home Assistant Sync Now command")
		}
		b.engine.TriggerManualSync()
		_ = b.publishState(client, stateTopic, autoSyncStateTopic)
	case cmdAutoSyncTopic:
		switch strings.ToUpper(payload) {
		case "OFF", "PAUSE", "FALSE", "0":
			b.engine.SetPaused(true)
		case "ON", "RESUME", "TRUE", "1":
			b.engine.SetPaused(false)
		}
		_ = b.publishState(client, stateTopic, autoSyncStateTopic)
	}
}

func (b *Bridge) publishState(client *Client, stateTopic, autoSyncStateTopic string) error {
	snap := b.engine.Snapshot()

	lastSentryTitle := "None"
	lastSentryLoc := ""
	lastSentryTime := ""
	if b.ledger != nil {
		for _, ev := range b.ledger.ListEvents(25) {
			if ev.FolderType == "SentryClips" {
				lastSentryTitle = storage.ReasonLabel(ev.Reason)
				lastSentryLoc = strings.Trim(strings.Join([]string{ev.Street, ev.City}, ", "), ", ")
				lastSentryTime = ev.EventTime.UTC().Format(time.RFC3339)
				break
			}
		}
	}

	payload := map[string]any{
		"phase":               string(snap.Phase),
		"paused":              snap.Paused,
		"in_quiet_hours":      snap.InQuietHours,
		"usb_attached":        boolOnOff(snap.GadgetAttached),
		"home_wifi":           boolOnOff(snap.WiFi.IsHome),
		"wifi_ssid":           snap.WiFi.SSID,
		"wifi_ip":             snap.WiFi.IP,
		"cpu_temp_c":          round1(snap.Telemetry.CPUTempC),
		"cpu_usage_pct":       round1(snap.Telemetry.CPUUsagePct),
		"mem_usage_pct":       round1(snap.Telemetry.RAMUsedPct),
		"sd_usage_pct":        round1(snap.DataUsage.UsedPercent),
		"teslacam_usage_pct":  round1(snap.ImageUsage.UsedPercent),
		"media_usage_pct":     round1(snap.MediaUsage.UsedPercent),
		"staged_media_count":  snap.StagedMediaCount,
		"power_warning":       boolOnOff(snap.Telemetry.UnderVoltageNow || snap.Telemetry.UnderVoltageOccurred),
		"last_sentry_event":   lastSentryTitle,
		"last_sentry_loc":     lastSentryLoc,
		"last_sentry_time":    lastSentryTime,
		"uptime_sec":          snap.UptimeSec,
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	if err := client.Publish(stateTopic, raw, true); err != nil {
		return err
	}
	autoState := "ON"
	if snap.Paused {
		autoState = "OFF"
	}
	return client.Publish(autoSyncStateTopic, []byte(autoState), true)
}

func (b *Bridge) publishDiscoveryConfigs(client *Client, deviceName, devID, discPrefix, prefix string) error {
	if strings.TrimSpace(deviceName) == "" {
		deviceName = "SentryVault"
	}
	device := map[string]any{
		"identifiers":  []string{"sentryvault_" + devID},
		"name":         deviceName,
		"manufacturer": "SentryVault",
		"model":        "TeslaCam & Media Pi Hub",
		"sw_version":   b.version,
	}
	availTopic := prefix + "/availability"
	stateTopic := prefix + "/state"

	type entityDef struct {
		component string
		objectID  string
		cfg       map[string]any
	}

	entities := []entityDef{
		{
			component: "sensor", objectID: "sync_phase",
			cfg: map[string]any{
				"name": "Sync Phase", "icon": "mdi:sync",
				"state_topic": stateTopic, "value_template": "{{ value_json.phase }}",
			},
		},
		{
			component: "sensor", objectID: "cpu_temp",
			cfg: map[string]any{
				"name": "CPU Temperature", "device_class": "temperature", "unit_of_measurement": "°C", "state_class": "measurement",
				"state_topic": stateTopic, "value_template": "{{ value_json.cpu_temp_c }}",
			},
		},
		{
			component: "sensor", objectID: "cpu_usage",
			cfg: map[string]any{
				"name": "CPU Usage", "icon": "mdi:cpu-64-bit", "unit_of_measurement": "%", "state_class": "measurement",
				"state_topic": stateTopic, "value_template": "{{ value_json.cpu_usage_pct }}",
			},
		},
		{
			component: "sensor", objectID: "mem_usage",
			cfg: map[string]any{
				"name": "Memory Usage", "icon": "mdi:memory", "unit_of_measurement": "%", "state_class": "measurement",
				"state_topic": stateTopic, "value_template": "{{ value_json.mem_usage_pct }}",
			},
		},
		{
			component: "sensor", objectID: "sd_usage",
			cfg: map[string]any{
				"name": "SD Card Usage", "icon": "mdi:micro-sd", "unit_of_measurement": "%", "state_class": "measurement",
				"state_topic": stateTopic, "value_template": "{{ value_json.sd_usage_pct }}",
			},
		},
		{
			component: "sensor", objectID: "teslacam_usage",
			cfg: map[string]any{
				"name": "TeslaCam Usage", "icon": "mdi:cctv", "unit_of_measurement": "%", "state_class": "measurement",
				"state_topic": stateTopic, "value_template": "{{ value_json.teslacam_usage_pct }}",
			},
		},
		{
			component: "sensor", objectID: "staged_media",
			cfg: map[string]any{
				"name": "Staged Media Files", "icon": "mdi:music-box-multiple", "state_class": "measurement",
				"state_topic": stateTopic, "value_template": "{{ value_json.staged_media_count }}",
			},
		},
		{
			component: "sensor", objectID: "last_sentry_event",
			cfg: map[string]any{
				"name": "Last Sentry Event", "icon": "mdi:shield-car",
				"state_topic": stateTopic, "value_template": "{{ value_json.last_sentry_event }}",
				"json_attributes_topic": stateTopic,
			},
		},
		{
			component: "binary_sensor", objectID: "usb_attached",
			cfg: map[string]any{
				"name": "USB Attached to Tesla", "device_class": "connectivity", "icon": "mdi:usb",
				"state_topic": stateTopic, "value_template": "{{ value_json.usb_attached }}",
				"payload_on": "ON", "payload_off": "OFF",
			},
		},
		{
			component: "binary_sensor", objectID: "home_wifi",
			cfg: map[string]any{
				"name": "Home Wi-Fi", "device_class": "connectivity", "icon": "mdi:wifi",
				"state_topic": stateTopic, "value_template": "{{ value_json.home_wifi }}",
				"payload_on": "ON", "payload_off": "OFF",
			},
		},
		{
			component: "binary_sensor", objectID: "power_warning",
			cfg: map[string]any{
				"name": "Power Warning", "device_class": "problem", "icon": "mdi:flash-alert",
				"state_topic": stateTopic, "value_template": "{{ value_json.power_warning }}",
				"payload_on": "ON", "payload_off": "OFF",
			},
		},
		{
			component: "button", objectID: "sync_now",
			cfg: map[string]any{
				"name": "Sync Now", "icon": "mdi:cloud-sync",
				"command_topic": prefix + "/cmd/sync", "payload_press": "SYNC",
			},
		},
		{
			component: "switch", objectID: "auto_sync",
			cfg: map[string]any{
				"name": "Auto-Sync", "icon": "mdi:autorenew",
				"state_topic":   prefix + "/state/auto_sync",
				"command_topic": prefix + "/cmd/auto_sync",
				"payload_on": "ON", "payload_off": "OFF",
				"state_on": "ON", "state_off": "OFF",
			},
		},
	}

	for _, e := range entities {
		e.cfg["unique_id"] = "sentryvault_" + devID + "_" + e.objectID
		e.cfg["availability_topic"] = availTopic
		e.cfg["device"] = device
		raw, err := json.Marshal(e.cfg)
		if err != nil {
			return err
		}
		topic := fmt.Sprintf("%s/%s/sentryvault_%s/%s/config", discPrefix, e.component, devID, e.objectID)
		if err := client.Publish(topic, raw, true); err != nil {
			return err
		}
	}
	return nil
}

func boolOnOff(v bool) string {
	if v {
		return "ON"
	}
	return "OFF"
}

func round1(v float64) float64 {
	return float64(int(v*10+0.5)) / 10
}

func sleepWithContext(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
