package web

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"runtime"
	"strings"
	"time"
)

func (s *Server) handleDiagnosticsBundle(w http.ResponseWriter, r *http.Request) {
	now := time.Now().UTC()
	ver := "dev"
	if s.updater != nil {
		ver = s.updater.CurrentVersion()
	}

	snap := s.engine.Snapshot()
	sanitizedCfg := s.store.Get().Sanitized()
	runs := s.ledger.ListSyncRuns(50)
	events := s.ledger.ListEvents(100)
	logs := s.logger.Recent(500)

	var ytStatus any
	if s.updater != nil {
		ytStatus = s.updater.YtDlpStatus(r.Context())
	}

	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)

	addFile := func(name string, data []byte) error {
		fh := &zip.FileHeader{
			Name:     name,
			Method:   zip.Deflate,
			Modified: now,
		}
		fw, err := zw.CreateHeader(fh)
		if err != nil {
			return err
		}
		_, err = fw.Write(data)
		return err
	}

	addJSON := func(name string, v any) error {
		raw, err := json.MarshalIndent(v, "", "  ")
		if err != nil {
			return err
		}
		return addFile(name, append(raw, '\n'))
	}

	readme := fmt.Sprintf(
		"SentryVault Diagnostic Bundle\n"+
			"=============================\n"+
			"Generated (UTC): %s\n"+
			"Version:         %s\n"+
			"Platform:        %s/%s (%s)\n"+
			"Device:          %s (mock=%v)\n\n"+
			"Privacy Notice:\n"+
			"All passwords, API keys, GitHub tokens, OAuth tokens, and webhook secrets\n"+
			"have been automatically redacted (\"********\") before export.\n",
		now.Format(time.RFC3339), ver, runtime.GOOS, runtime.GOARCH, runtime.Version(),
		sanitizedCfg.Device.Name, sanitizedCfg.Device.MockMode,
	)

	var logLines strings.Builder
	for _, entry := range logs {
		fmt.Fprintf(&logLines, "%s [%s] [%s] %s\n",
			entry.Timestamp.UTC().Format(time.RFC3339),
			entry.Level,
			entry.Component,
			entry.Message,
		)
	}

	statusPayload := map[string]any{
		"generated_at": now.Format(time.RFC3339),
		"version":      ver,
		"go_version":   runtime.Version(),
		"os":           runtime.GOOS,
		"arch":         runtime.GOARCH,
		"status":       snap,
		"yt_dlp":       ytStatus,
	}
	if s.wifiMgr != nil {
		statusPayload["wifi_setup"] = s.wifiMgr.State(r.Context())
	}

	diagPayload := map[string]any{
		"sync_runs": runs,
		"events":    events,
	}

	if err := addFile("README.txt", []byte(readme)); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if err := addJSON("status.json", statusPayload); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if err := addJSON("config-redacted.json", sanitizedCfg); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if err := addJSON("history.json", diagPayload); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if err := addFile("logs.txt", []byte(logLines.String())); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if err := zw.Close(); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	filename := fmt.Sprintf("sentryvault-diagnostics-%s.zip", now.Format("20060102-150405"))
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", filename))
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(buf.Bytes())
}
