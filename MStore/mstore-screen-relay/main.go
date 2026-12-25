package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/gorilla/websocket"
)

const (
	relayVersion       = "2.0.0"
	maxMsgBytes  int64 = 2 * 1024 * 1024 // 2 MB max per WS frame
	maxBodyBytes int64 = 4 * 1024 * 1024 // 4 MB max JSON file upload
	writeWait          = 10 * time.Second
	pongWait           = 60 * time.Second
	pingPeriod         = 20 * time.Second
	sendBufSize        = 64
	unpairedTTL        = 3 * time.Minute

	defaultBackupDir      = "/var/lib/mstore-backup"
	defaultFcmHmacSecret  = "MStore2_FCM_HmacKey_2026_Secure!"
	mergedBundleFileName  = "_merged_bundle.json"
	ephemeralReportTTL    = 120 * time.Second
	ephemeralTaskTTL      = 24 * time.Hour
	minOnDemandSyncGap    = 2 * time.Second
)

var (
	validRoomRe = regexp.MustCompile(`^[a-zA-Z0-9_-]{4,64}$`)
	safeIdRe    = regexp.MustCompile(`[^A-Za-z0-9_.-]`)
	dateStrRe   = regexp.MustCompile(`^(\d{2})/(\d{2})/(\d{4})\s+(\d{2}):(\d{2})(?::(\d{2}))?$`)
	dateOnlyRe  = regexp.MustCompile(`^(\d{2}/\d{2}/\d{4})`)

	managedFileOrder = []string{
		"config.json",
		"no_auto_update_app.json",
		"remote_devices.json",
		"support_devices.json",
		"update.json",
		"newfeeds.json",
	}
	managedFilesSet = map[string]bool{
		"config.json":             true,
		"no_auto_update_app.json": true,
		"remote_devices.json":     true,
		"support_devices.json":    true,
		"update.json":             true,
		"newfeeds.json":           true,
	}

	upgrader = websocket.Upgrader{
		ReadBufferSize:  64 * 1024,
		WriteBufferSize: 64 * 1024,
		CheckOrigin:     func(r *http.Request) bool { return true },
	}
)

// ==================== CORS & HTTP HELPERS ====================

func setCorsHeaders(w http.ResponseWriter) {
	h := w.Header()
	h.Set("Access-Control-Allow-Origin", "*")
	h.Set("Access-Control-Allow-Methods", "GET, HEAD, POST, PUT, DELETE, OPTIONS")
	h.Set("Access-Control-Allow-Headers", "*")
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	setCorsHeaders(w)
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeRawJSON(w http.ResponseWriter, status int, raw []byte, cacheControl string, headOnly bool) {
	setCorsHeaders(w)
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	if cacheControl != "" {
		w.Header().Set("Cache-Control", cacheControl)
	} else {
		w.Header().Set("Cache-Control", "no-store, no-cache, must-revalidate")
	}
	w.WriteHeader(status)
	if !headOnly && len(raw) > 0 {
		_, _ = w.Write(raw)
	}
}

func formatVnDateTime(t time.Time) string {
	vn := t.UTC().Add(7 * time.Hour)
	return fmt.Sprintf("%02d/%02d/%04d %02d:%02d:%02d",
		vn.Day(), int(vn.Month()), vn.Year(), vn.Hour(), vn.Minute(), vn.Second())
}

func extractDateOnly(s string) string {
	m := dateOnlyRe.FindStringSubmatch(strings.TrimSpace(s))
	if len(m) >= 2 {
		return m[1]
	}
	return ""
}

func isValidDateStr(s string) bool {
	m := dateStrRe.FindStringSubmatch(strings.TrimSpace(s))
	if len(m) < 4 {
		return false
	}
	year, err := strconv.Atoi(m[3])
	if err != nil {
		return false
	}
	maxYear := time.Now().UTC().Add(7*time.Hour).Year() + 1
	return year >= 2024 && year <= maxYear
}

func computeHmacSha256Hex(secret, message string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte(message))
	return hex.EncodeToString(mac.Sum(nil))
}

func cleanID(raw string) string {
	return safeIdRe.ReplaceAllString(strings.TrimSpace(raw), "")
}

func writeFileAtomic(dir, filename string, data []byte) error {
	if dir == "" {
		return nil
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	dst := filepath.Join(dir, filename)
	if cur, err := os.ReadFile(dst); err == nil && bytes.Equal(cur, data) {
		return nil // Không ghi lại eMMC nếu dữ liệu giống hệt
	}
	tmp := dst + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, dst)
}

// ==================== BACKUP STORE (TIER #2 FALLBACK + STARTUP SYNC) ====================

type ephemeralItem struct {
	data      []byte
	expiresAt time.Time
}

type BackupStore struct {
	mu            sync.RWMutex
	backupDir     string
	cfWorkerURL   string
	adminSecret   string
	hmacSecret    string
	httpClient    *http.Client

	files           map[string][]byte
	mergedBundle    []byte
	reports         map[string]ephemeralItem
	tasks           map[string]ephemeralItem
	lastSyncAt      time.Time
	lastSyncTrigger string
	lastSyncStatus  string
	lastSyncFiles   int

	syncMu       sync.Mutex
	lastManualAt time.Time
}

func newBackupStore(backupDir, cfWorkerURL, adminSecret, hmacSecret string) *BackupStore {
	if backupDir == "" {
		backupDir = defaultBackupDir
	}
	if hmacSecret == "" {
		hmacSecret = defaultFcmHmacSecret
	}
	bs := &BackupStore{
		backupDir:   backupDir,
		cfWorkerURL: strings.TrimRight(strings.TrimSpace(cfWorkerURL), "/"),
		adminSecret: strings.TrimSpace(adminSecret),
		hmacSecret:  hmacSecret,
		httpClient: &http.Client{
			Timeout: 12 * time.Second,
		},
		files:   make(map[string][]byte),
		reports: make(map[string]ephemeralItem),
		tasks:   make(map[string]ephemeralItem),
	}
	bs.loadFromDisk()
	return bs
}

func (b *BackupStore) isAuthorized(r *http.Request) bool {
	if b.adminSecret == "" {
		return false
	}
	provided := strings.TrimSpace(r.Header.Get("X-Admin-Secret"))
	if provided == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(provided), []byte(b.adminSecret)) == 1
}

func (b *BackupStore) loadFromDisk() {
	b.mu.Lock()
	defer b.mu.Unlock()

	loaded := 0
	for _, name := range managedFileOrder {
		raw, err := os.ReadFile(filepath.Join(b.backupDir, name))
		if err != nil || len(bytes.TrimSpace(raw)) == 0 {
			continue
		}
		if !json.Valid(raw) {
			log.Printf("[backup] bỏ qua file đĩa lỗi JSON: %s", name)
			continue
		}
		b.files[name] = raw
		loaded++
	}
	b.rebuildMergedLocked(false)
	if loaded > 0 {
		log.Printf("[backup] đã nạp sẵn %d file từ đĩa %s (bundle=%d bytes)", loaded, b.backupDir, len(b.mergedBundle))
	}
}

func (b *BackupStore) rebuildMergedLocked(persistDisk bool) []byte {
	cfgRaw, ok := b.files["config.json"]
	if !ok || len(cfgRaw) == 0 {
		return nil
	}
	var merged map[string]any
	if err := json.Unmarshal(cfgRaw, &merged); err != nil {
		return nil
	}
	// Không bao giờ gộp remote_devices vào /config.json (giống cloudflare_worker.js)
	delete(merged, "remote_devices")

	if noUpdRaw, ok := b.files["no_auto_update_app.json"]; ok && len(noUpdRaw) > 0 {
		var parsedNoUpd map[string]any
		if err := json.Unmarshal(noUpdRaw, &parsedNoUpd); err == nil {
			if inner, hasInner := parsedNoUpd["no_auto_update_app"]; hasInner {
				merged["no_auto_update_app"] = inner
			} else {
				merged["no_auto_update_app"] = parsedNoUpd
			}
		}
	}

	out, err := json.Marshal(merged)
	if err != nil {
		return nil
	}
	b.mergedBundle = out
	if persistDisk {
		_ = writeFileAtomic(b.backupDir, mergedBundleFileName, out)
	}
	return out
}

func (b *BackupStore) putFile(name string, raw []byte) (int, error) {
	if !managedFilesSet[name] {
		return 0, fmt.Errorf("invalid file name: %s", name)
	}
	if !json.Valid(raw) {
		return 0, fmt.Errorf("invalid JSON payload for %s", name)
	}
	cp := append([]byte(nil), raw...)

	b.mu.Lock()
	b.files[name] = cp
	var mergedSize int
	if name == "config.json" || name == "no_auto_update_app.json" {
		if m := b.rebuildMergedLocked(true); m != nil {
			mergedSize = len(m)
		}
	}
	b.mu.Unlock()

	if err := writeFileAtomic(b.backupDir, name, cp); err != nil {
		log.Printf("[backup] cảnh báo ghi đĩa %s: %v", name, err)
	}
	return mergedSize, nil
}

func (b *BackupStore) getFile(name string) ([]byte, bool) {
	b.mu.RLock()
	defer b.mu.RUnlock()
	raw, ok := b.files[name]
	if !ok {
		return nil, false
	}
	return append([]byte(nil), raw...), true
}

func (b *BackupStore) getMergedBundle() ([]byte, bool) {
	b.mu.RLock()
	if len(b.mergedBundle) > 0 {
		out := append([]byte(nil), b.mergedBundle...)
		b.mu.RUnlock()
		return out, true
	}
	b.mu.RUnlock()

	b.mu.Lock()
	defer b.mu.Unlock()
	m := b.rebuildMergedLocked(true)
	if len(m) == 0 {
		return nil, false
	}
	return append([]byte(nil), m...), true
}

func (b *BackupStore) fetchFileFromCloudflare(name string) ([]byte, int, error) {
	u := fmt.Sprintf("%s/api/file?name=%s", b.cfWorkerURL, url.QueryEscape(name))
	req, err := http.NewRequest(http.MethodGet, u, nil)
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("X-Admin-Secret", b.adminSecret)
	req.Header.Set("User-Agent", "MStoreLinuxBackup/2.0")

	resp, err := b.httpClient.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBodyBytes))
	if err != nil {
		return nil, resp.StatusCode, err
	}
	return body, resp.StatusCode, nil
}

// SyncFromCloudflare kéo đồng bộ 1 lần từ Cloudflare Worker (dùng khi Box Linux khởi động hoặc khi có yêu cầu sự kiện).
// KHÔNG có vòng lặp định kỳ 30 phút để tránh tốn chi phí đọc Cloudflare KV.
func (b *BackupStore) SyncFromCloudflare(trigger string, targetFiles []string) (int, int, string) {
	if b.cfWorkerURL == "" || b.adminSecret == "" {
		msg := "Chưa cấu hình CLOUDFLARE_WORKER_URL hoặc ADMIN_SECRET"
		b.mu.Lock()
		b.lastSyncTrigger = trigger
		b.lastSyncStatus = msg
		b.mu.Unlock()
		return 0, 0, msg
	}

	b.syncMu.Lock()
	defer b.syncMu.Unlock()

	filesToSync := targetFiles
	if len(filesToSync) == 0 {
		filesToSync = managedFileOrder
	}

	synced := 0
	failed := 0
	var errNotes []string
	for _, name := range filesToSync {
		name = strings.TrimSpace(name)
		if !managedFilesSet[name] {
			continue
		}
		raw, status, err := b.fetchFileFromCloudflare(name)
		if err != nil {
			failed++
			errNotes = append(errNotes, fmt.Sprintf("%s:%v", name, err))
			continue
		}
		if status == http.StatusNotFound {
			// File tùy chọn như update.json / newfeeds.json có thể chưa tồn tại trên KV
			continue
		}
		if status < 200 || status >= 300 {
			failed++
			errNotes = append(errNotes, fmt.Sprintf("%s:HTTP%d", name, status))
			continue
		}
		if _, err := b.putFile(name, raw); err != nil {
			failed++
			errNotes = append(errNotes, fmt.Sprintf("%s:json", name))
			continue
		}
		synced++
	}

	statusMsg := fmt.Sprintf("ok (%d synced, %d failed)", synced, failed)
	if len(errNotes) > 0 {
		statusMsg = fmt.Sprintf("partial (%d synced, %d failed: %s)", synced, failed, strings.Join(errNotes, "; "))
	}

	b.mu.Lock()
	b.lastSyncAt = time.Now()
	b.lastSyncTrigger = trigger
	b.lastSyncStatus = statusMsg
	b.lastSyncFiles = len(b.files)
	b.mu.Unlock()

	log.Printf("[backup-sync:%s] %s", trigger, statusMsg)
	return synced, failed, statusMsg
}

func (b *BackupStore) runStartupSync() {
	if b.cfWorkerURL == "" || b.adminSecret == "" {
		log.Printf("[backup-sync:startup] bỏ qua (chưa đặt CLOUDFLARE_WORKER_URL / ADMIN_SECRET)")
		return
	}
	// Chờ nhẹ mạng/DNS sẵn sàng sau khi Box Linux vừa bật nguồn, tối đa 3 lần thử rồi dừng hẳn
	delays := []time.Duration{2 * time.Second, 8 * time.Second, 20 * time.Second}
	for i, d := range delays {
		time.Sleep(d)
		synced, failed, _ := b.SyncFromCloudflare("startup", nil)
		if synced > 0 && failed == 0 {
			return
		}
		if i < len(delays)-1 {
			log.Printf("[backup-sync:startup] thử lại lần %d/%d sau %v...", i+2, len(delays), delays[i+1])
		}
	}
}

func (b *BackupStore) cleanupEphemeral() {
	now := time.Now()
	b.mu.Lock()
	defer b.mu.Unlock()
	for k, v := range b.reports {
		if now.After(v.expiresAt) {
			delete(b.reports, k)
		}
	}
	for k, v := range b.tasks {
		if now.After(v.expiresAt) {
			delete(b.tasks, k)
		}
	}
}

func (b *BackupStore) statusSnapshot() map[string]any {
	b.mu.RLock()
	defer b.mu.RUnlock()
	lastAt := ""
	if !b.lastSyncAt.IsZero() {
		lastAt = formatVnDateTime(b.lastSyncAt)
	}
	return map[string]any{
		"backupReady":     len(b.mergedBundle) > 0,
		"backupFiles":     len(b.files),
		"lastSyncAt":      lastAt,
		"lastSyncTrigger": b.lastSyncTrigger,
		"lastSyncStatus":  b.lastSyncStatus,
	}
}

// ==================== BACKUP HTTP HANDLERS ====================

func (b *BackupStore) handleConfig(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodOptions {
		setCorsHeaders(w)
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "Method Not Allowed"})
		return
	}
	bundle, ok := b.getMergedBundle()
	if !ok {
		setCorsHeaders(w)
		http.Error(w, "Backup config.json not ready", http.StatusNotFound)
		return
	}
	writeRawJSON(w, http.StatusOK, bundle, "no-store, no-cache, must-revalidate", r.Method == http.MethodHead)
}

func (b *BackupStore) handlePublicJsonFile(fileName string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodOptions {
			setCorsHeaders(w)
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "Method Not Allowed"})
			return
		}
		raw, ok := b.getFile(fileName)
		if !ok {
			setCorsHeaders(w)
			http.Error(w, "Backup key not found: "+fileName, http.StatusNotFound)
			return
		}
		writeRawJSON(w, http.StatusOK, raw, "public, max-age=60", r.Method == http.MethodHead)
	}
}

func (b *BackupStore) handleApiFile(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodOptions {
		setCorsHeaders(w)
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if !b.isAuthorized(r) {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Unauthorized"})
		return
	}

	name := strings.TrimSpace(r.URL.Query().Get("name"))
	if r.URL.Path == "/api/config" {
		name = "config.json"
	}
	if !managedFilesSet[name] {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid file name: " + name})
		return
	}

	switch r.Method {
	case http.MethodGet:
		raw, ok := b.getFile(name)
		if !ok {
			switch name {
			case "no_auto_update_app.json":
				writeJSON(w, http.StatusOK, map[string]any{"active": true, "help_device": []any{}, "applications": []any{}})
				return
			case "remote_devices.json":
				writeJSON(w, http.StatusOK, map[string]any{"tasks": []any{}})
				return
			case "support_devices.json":
				writeJSON(w, http.StatusOK, []any{})
				return
			default:
				writeJSON(w, http.StatusNotFound, map[string]any{"error": name + " not found in backup"})
				return
			}
		}
		writeRawJSON(w, http.StatusOK, raw, "no-store", false)

	case http.MethodPut, http.MethodPost:
		body, err := io.ReadAll(io.LimitReader(r.Body, maxBodyBytes))
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Failed to read body"})
			return
		}
		mergedSize, err := b.putFile(name, body)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		b.mu.Lock()
		b.lastSyncAt = time.Now()
		b.lastSyncTrigger = "mirror:" + name
		b.lastSyncStatus = "ok (pushed)"
		b.lastSyncFiles = len(b.files)
		b.mu.Unlock()
		log.Printf("[backup-mirror] updated %s (%d bytes, bundle=%d bytes)", name, len(body), mergedSize)
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":         true,
			"file":       name,
			"size":       len(body),
			"mergedSize": mergedSize,
			"storage":    "linux-backup",
		})

	default:
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "Method Not Allowed"})
	}
}

func (b *BackupStore) handleRebuild(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodOptions {
		setCorsHeaders(w)
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "Method Not Allowed"})
		return
	}
	if !b.isAuthorized(r) {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Unauthorized"})
		return
	}
	b.mu.Lock()
	m := b.rebuildMergedLocked(true)
	b.mu.Unlock()
	if len(m) == 0 {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "config.json chưa có trong backup"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "mergedSize": len(m)})
}

func (b *BackupStore) handleSyncFromCF(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodOptions {
		setCorsHeaders(w)
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "Method Not Allowed"})
		return
	}
	if !b.isAuthorized(r) {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Unauthorized"})
		return
	}

	b.mu.Lock()
	tooSoon := time.Since(b.lastManualAt) < minOnDemandSyncGap
	if !tooSoon {
		b.lastManualAt = time.Now()
	}
	b.mu.Unlock()
	if tooSoon {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "skipped": true, "reason": "debounced"})
		return
	}

	rawFiles := strings.TrimSpace(r.URL.Query().Get("files"))
	var targets []string
	if rawFiles != "" {
		for _, part := range strings.Split(rawFiles, ",") {
			p := strings.TrimSpace(part)
			if managedFilesSet[p] {
				targets = append(targets, p)
			}
		}
	}
	trigger := strings.TrimSpace(r.URL.Query().Get("trigger"))
	if trigger == "" {
		trigger = "client_action"
	}

	synced, failed, msg := b.SyncFromCloudflare(trigger, targets)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      failed == 0,
		"synced":  synced,
		"failed":  failed,
		"message": msg,
	})
}

func (b *BackupStore) handleSupport(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodOptions {
		setCorsHeaders(w)
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "Method Not Allowed"})
		return
	}
	rawBody, err := io.ReadAll(io.LimitReader(r.Body, 4096))
	if err != nil || len(rawBody) > 2048 {
		writeJSON(w, http.StatusRequestEntityTooLarge, map[string]any{"error": "Payload too large"})
		return
	}

	var body map[string]any
	if err := json.Unmarshal(rawBody, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid JSON"})
		return
	}

	strVal := func(k string) string {
		if v, ok := body[k]; ok && v != nil {
			return strings.TrimSpace(fmt.Sprint(v))
		}
		return ""
	}
	sliceStr := func(s string, max int) string {
		runes := []rune(s)
		if len(runes) > max {
			return string(runes[:max])
		}
		return s
	}

	deviceID := cleanID(strVal("deviceID"))
	_, hasSN := body["SN"]
	_, hasBT := body["BT"]
	_, hasNote := body["note"]
	hasExtended := hasSN || hasBT || hasNote
	rawSn := sliceStr(strVal("SN"), 80)
	rawBt := sliceStr(strVal("BT"), 40)
	rawInstall := strVal("dateInstallMStore")
	rawCreate := strVal("dateCreate")
	rawNote := sliceStr(strVal("note"), 300)
	sig := strings.ToLower(strVal("sig"))

	if deviceID == "" || sig == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Missing deviceID or sig"})
		return
	}

	var expectedSig string
	if hasExtended {
		expectedSig = computeHmacSha256Hex(b.hmacSecret,
			fmt.Sprintf("%s|%s|%s|%s|%s|%s", deviceID, rawSn, rawBt, rawInstall, rawCreate, rawNote))
	} else {
		expectedSig = computeHmacSha256Hex(b.hmacSecret,
			fmt.Sprintf("%s|%s|%s", deviceID, rawInstall, rawCreate))
	}
	if subtle.ConstantTimeCompare([]byte(sig), []byte(expectedSig)) != 1 {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "Invalid signature"})
		return
	}

	serverNowVn := formatVnDateTime(time.Now())
	serverTodayVn := extractDateOnly(serverNowVn)
	dateCreate := serverNowVn
	incomingInstall := ""
	if isValidDateStr(rawInstall) {
		incomingInstall = rawInstall
	}

	b.mu.Lock()
	var list []map[string]any
	if existingRaw, ok := b.files["support_devices.json"]; ok && len(existingRaw) > 0 {
		_ = json.Unmarshal(existingRaw, &list)
	}

	foundIdx := -1
	for i, item := range list {
		if item == nil {
			continue
		}
		if strings.TrimSpace(fmt.Sprint(item["deviceID"])) == deviceID {
			foundIdx = i
			break
		}
	}

	formattedNoteLine := ""
	if rawNote != "" {
		formattedNoteLine = dateCreate + " - " + rawNote
	}

	var entry map[string]any
	updated := false
	if foundIdx >= 0 {
		oldEntry := list[foundIdx]
		oldDateCreate := strings.TrimSpace(fmt.Sprint(oldEntry["dateCreate"]))
		if extractDateOnly(oldDateCreate) == serverTodayVn {
			b.mu.Unlock()
			writeJSON(w, http.StatusTooManyRequests, map[string]any{
				"ok":             false,
				"code":           "RATE_LIMITED",
				"message":        "Hôm nay thiết bị này đã gửi yêu cầu hỗ trợ rồi (tối đa 1 lần/ngày).",
				"lastDateCreate": oldDateCreate,
			})
			return
		}
		oldInstall := strings.TrimSpace(fmt.Sprint(oldEntry["dateInstallMStore"]))
		keptInstall := dateCreate
		if isValidDateStr(oldInstall) {
			keptInstall = oldInstall
		} else if incomingInstall != "" {
			keptInstall = incomingInstall
		}
		oldSn := ""
		if v, ok := oldEntry["SN"].(string); ok {
			oldSn = strings.TrimSpace(v)
		}
		oldBt := ""
		if v, ok := oldEntry["BT"].(string); ok {
			oldBt = strings.TrimSpace(v)
		}
		finalSn := oldSn
		if rawSn != "" && strings.ToLower(rawSn) != "unknown" {
			finalSn = rawSn
		} else if finalSn == "" {
			finalSn = rawSn
		}
		finalBt := oldBt
		if rawBt != "" && strings.ToLower(rawBt) != "unknown" {
			finalBt = rawBt
		} else if finalBt == "" {
			finalBt = rawBt
		}
		keptNote := ""
		if v, ok := oldEntry["note"].(string); ok {
			keptNote = strings.TrimSpace(v)
		}
		finalNote := keptNote
		if formattedNoteLine != "" {
			if keptNote != "" {
				finalNote = keptNote + "\n" + formattedNoteLine
			} else {
				finalNote = formattedNoteLine
			}
		}
		keptLocked, _ := oldEntry["locked"].(bool)

		entry = map[string]any{
			"deviceID":          deviceID,
			"SN":                finalSn,
			"BT":                finalBt,
			"dateInstallMStore": keptInstall,
			"dateCreate":        dateCreate,
			"note":              finalNote,
			"locked":            keptLocked,
		}
		list = append(list[:foundIdx], list[foundIdx+1:]...)
		list = append([]map[string]any{entry}, list...)
		updated = true
	} else {
		installVal := dateCreate
		if incomingInstall != "" {
			installVal = incomingInstall
		}
		entry = map[string]any{
			"deviceID":          deviceID,
			"SN":                rawSn,
			"BT":                rawBt,
			"dateInstallMStore": installVal,
			"dateCreate":        dateCreate,
			"note":              formattedNoteLine,
			"locked":            false,
		}
		list = append([]map[string]any{entry}, list...)
	}

	encoded, err := json.MarshalIndent(list, "", "  ")
	if err == nil {
		b.files["support_devices.json"] = encoded
	}
	b.mu.Unlock()

	if err == nil {
		_ = writeFileAtomic(b.backupDir, "support_devices.json", encoded)
	}
	log.Printf("[backup-support] saved deviceID=%s updated=%v total=%d", deviceID, updated, len(list))
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"updated": updated,
		"entry":   entry,
		"total":   len(list),
		"storage": "linux-backup",
	})
}

func (b *BackupStore) handleReport(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodOptions {
		setCorsHeaders(w)
		w.WriteHeader(http.StatusNoContent)
		return
	}
	switch r.Method {
	case http.MethodPost:
		rawBody, err := io.ReadAll(io.LimitReader(r.Body, 262145))
		if err != nil || len(rawBody) > 262144 {
			writeJSON(w, http.StatusRequestEntityTooLarge, map[string]any{"error": "Payload too large"})
			return
		}
		var rep map[string]any
		if err := json.Unmarshal(rawBody, &rep); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid JSON"})
			return
		}
		taskID := cleanID(fmt.Sprint(rep["taskId"]))
		deviceID := cleanID(fmt.Sprint(rep["deviceId"]))
		if taskID == "" || deviceID == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Missing taskId or deviceId"})
			return
		}
		key := taskID + ":" + deviceID
		b.mu.Lock()
		b.reports[key] = ephemeralItem{data: rawBody, expiresAt: time.Now().Add(ephemeralReportTTL)}
		b.mu.Unlock()
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "storage": "linux-backup"})

	case http.MethodGet:
		if !b.isAuthorized(r) {
			writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "Unauthorized"})
			return
		}
		taskID := cleanID(r.URL.Query().Get("taskId"))
		deviceID := cleanID(r.URL.Query().Get("deviceId"))
		if taskID == "" || deviceID == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Missing taskId or deviceId"})
			return
		}
		key := taskID + ":" + deviceID
		b.mu.Lock()
		item, ok := b.reports[key]
		if ok {
			delete(b.reports, key)
		}
		b.mu.Unlock()

		if ok && time.Now().Before(item.expiresAt) {
			var parsed any
			if err := json.Unmarshal(item.data, &parsed); err == nil {
				writeJSON(w, http.StatusOK, map[string]any{"found": true, "reports": []any{parsed}})
				return
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{"found": false, "reports": []any{}})

	default:
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "Method Not Allowed"})
	}
}

func (b *BackupStore) handleTask(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodOptions {
		setCorsHeaders(w)
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "Method Not Allowed"})
		return
	}
	taskID := cleanID(r.URL.Query().Get("id"))
	if taskID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Missing id"})
		return
	}
	b.mu.RLock()
	item, ok := b.tasks[taskID]
	b.mu.RUnlock()
	if !ok || time.Now().After(item.expiresAt) {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "Task not found"})
		return
	}
	writeRawJSON(w, http.StatusOK, item.data, "no-store", false)
}

func (b *BackupStore) handlePending(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodOptions {
		setCorsHeaders(w)
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "Method Not Allowed"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "tasks": []any{}})
}

// ==================== WEBSOCKET RELAY HUB ====================

type outboundMsg struct {
	msgType int
	data    []byte
}

type Peer struct {
	role      string
	roomID    string
	conn      *websocket.Conn
	send      chan outboundMsg
	done      chan struct{}
	closeOnce sync.Once
}

func newPeer(role, roomID string, conn *websocket.Conn) *Peer {
	return &Peer{
		role:   role,
		roomID: roomID,
		conn:   conn,
		send:   make(chan outboundMsg, sendBufSize),
		done:   make(chan struct{}),
	}
}

func (p *Peer) Close() {
	p.closeOnce.Do(func() {
		close(p.done)
		_ = p.conn.Close()
	})
}

func (p *Peer) Enqueue(msgType int, data []byte) bool {
	msg := outboundMsg{msgType: msgType, data: data}
	if msgType == websocket.BinaryMessage {
		select {
		case <-p.done:
			return false
		case p.send <- msg:
			return true
		default:
			return false
		}
	}
	select {
	case <-p.done:
		return false
	case p.send <- msg:
		return true
	case <-time.After(200 * time.Millisecond):
		return false
	}
}

func (p *Peer) SendJSON(v any) {
	b, err := json.Marshal(v)
	if err != nil {
		return
	}
	p.Enqueue(websocket.TextMessage, b)
}

func (p *Peer) writePump() {
	ticker := time.NewTicker(pingPeriod)
	defer func() {
		ticker.Stop()
		p.Close()
	}()

	for {
		select {
		case <-p.done:
			_ = p.conn.SetWriteDeadline(time.Now().Add(writeWait))
			_ = p.conn.WriteMessage(
				websocket.CloseMessage,
				websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""),
			)
			return
		case msg := <-p.send:
			_ = p.conn.SetWriteDeadline(time.Now().Add(writeWait))
			if err := p.conn.WriteMessage(msg.msgType, msg.data); err != nil {
				return
			}
		case <-ticker.C:
			_ = p.conn.SetWriteDeadline(time.Now().Add(writeWait))
			if err := p.conn.WriteMessage(websocket.PingMessage, nil); err != nil {
				return
			}
		}
	}
}

type Room struct {
	id           string
	token        string
	createdAt    time.Time
	lastActivity time.Time
	device       *Peer
	viewer       *Peer
}

type Hub struct {
	mu            sync.Mutex
	rooms         map[string]*Room
	maxRooms      int
	maxSessionTTL time.Duration
	relaySecret   string
	startedAt     time.Time
	backup        *BackupStore
}

func newHub(maxRooms int, maxSessionTTL time.Duration, relaySecret string, backup *BackupStore) *Hub {
	return &Hub{
		rooms:         make(map[string]*Room),
		maxRooms:      maxRooms,
		maxSessionTTL: maxSessionTTL,
		relaySecret:   relaySecret,
		startedAt:     time.Now(),
		backup:        backup,
	}
}

func (h *Hub) runJanitor(stop <-chan struct{}) {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-stop:
			return
		case <-ticker.C:
			h.cleanupExpiredRooms()
			if h.backup != nil {
				h.backup.cleanupEphemeral()
			}
		}
	}
}

func (h *Hub) cleanupExpiredRooms() {
	now := time.Now()
	type expiredTarget struct {
		peer   *Peer
		roomID string
	}
	var toClose []expiredTarget

	h.mu.Lock()
	for id, r := range h.rooms {
		bothPresent := r.device != nil && r.viewer != nil
		expiredSession := now.Sub(r.createdAt) > h.maxSessionTTL
		expiredUnpaired := !bothPresent && now.Sub(r.lastActivity) > unpairedTTL
		empty := r.device == nil && r.viewer == nil

		if empty || expiredSession || expiredUnpaired {
			if r.device != nil {
				toClose = append(toClose, expiredTarget{peer: r.device, roomID: id})
			}
			if r.viewer != nil {
				toClose = append(toClose, expiredTarget{peer: r.viewer, roomID: id})
			}
			delete(h.rooms, id)
		}
	}
	h.mu.Unlock()

	for _, t := range toClose {
		t.peer.SendJSON(map[string]any{
			"type":   "relay_status",
			"status": "session_expired",
			"room":   t.roomID,
		})
		t.peer.Close()
	}
}

func (h *Hub) handleHealth(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodOptions {
		setCorsHeaders(w)
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	// Bảo đảm đường dẫn không khớp các route khác (trừ "/" và "/health") trả về 404
	if r.URL.Path != "/" && r.URL.Path != "/health" {
		setCorsHeaders(w)
		http.NotFound(w, r)
		return
	}

	h.mu.Lock()
	activeRooms := len(h.rooms)
	h.mu.Unlock()

	setCorsHeaders(w)
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodHead {
		return
	}
	resp := map[string]any{
		"ok":          true,
		"service":     "mstore-screen-relay",
		"version":     relayVersion,
		"activeRooms": activeRooms,
		"uptimeSec":   int64(time.Since(h.startedAt).Seconds()),
	}
	if h.backup != nil {
		for k, v := range h.backup.statusSnapshot() {
			resp[k] = v
		}
	}
	_ = json.NewEncoder(w).Encode(resp)
}

func (h *Hub) handleWS(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	roomID := strings.TrimSpace(q.Get("room"))
	role := strings.ToLower(strings.TrimSpace(q.Get("role")))
	token := strings.TrimSpace(q.Get("token"))

	if h.relaySecret != "" {
		providedSecret := strings.TrimSpace(q.Get("secret"))
		if providedSecret == "" {
			providedSecret = strings.TrimSpace(r.Header.Get("X-Relay-Secret"))
		}
		if subtle.ConstantTimeCompare([]byte(providedSecret), []byte(h.relaySecret)) != 1 {
			http.Error(w, "Forbidden: invalid relay secret", http.StatusForbidden)
			return
		}
	}

	if !validRoomRe.MatchString(roomID) {
		http.Error(w, "Bad Request: invalid room", http.StatusBadRequest)
		return
	}
	if role != "device" && role != "viewer" {
		http.Error(w, "Bad Request: role must be device or viewer", http.StatusBadRequest)
		return
	}
	if len(token) < 8 || len(token) > 128 {
		http.Error(w, "Bad Request: invalid token length", http.StatusBadRequest)
		return
	}

	h.mu.Lock()
	existing, ok := h.rooms[roomID]
	if ok {
		if subtle.ConstantTimeCompare([]byte(existing.token), []byte(token)) != 1 {
			h.mu.Unlock()
			http.Error(w, "Forbidden: invalid room token", http.StatusForbidden)
			return
		}
	} else if len(h.rooms) >= h.maxRooms {
		h.mu.Unlock()
		http.Error(w, "Service Unavailable: max rooms reached", http.StatusServiceUnavailable)
		return
	}
	h.mu.Unlock()

	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		log.Printf("[ws] upgrade failed room=%s role=%s err=%v", roomID, role, err)
		return
	}

	peer := newPeer(role, roomID, conn)
	var replacedPeer *Peer
	var otherPeer *Peer

	h.mu.Lock()
	room, exists := h.rooms[roomID]
	if !exists {
		if len(h.rooms) >= h.maxRooms {
			h.mu.Unlock()
			peer.Close()
			return
		}
		now := time.Now()
		room = &Room{
			id:           roomID,
			token:        token,
			createdAt:    now,
			lastActivity: now,
		}
		h.rooms[roomID] = room
	} else if subtle.ConstantTimeCompare([]byte(room.token), []byte(token)) != 1 {
		h.mu.Unlock()
		peer.Close()
		return
	}

	room.lastActivity = time.Now()
	if role == "device" {
		replacedPeer = room.device
		room.device = peer
		otherPeer = room.viewer
	} else {
		replacedPeer = room.viewer
		room.viewer = peer
		otherPeer = room.device
	}
	h.mu.Unlock()

	if replacedPeer != nil {
		replacedPeer.SendJSON(map[string]any{
			"type":   "relay_status",
			"status": "replaced",
			"room":   roomID,
		})
		replacedPeer.Close()
	}

	log.Printf("[ws] joined room=%s role=%s paired=%v", roomID, role, otherPeer != nil)
	go peer.writePump()

	if otherPeer != nil {
		pairedMsg := map[string]any{
			"type":   "relay_status",
			"status": "paired",
			"room":   roomID,
		}
		peer.SendJSON(pairedMsg)
		otherPeer.SendJSON(pairedMsg)
	} else {
		waitStatus := "waiting_device"
		if role == "device" {
			waitStatus = "waiting_viewer"
		}
		peer.SendJSON(map[string]any{
			"type":   "relay_status",
			"status": waitStatus,
			"room":   roomID,
		})
	}

	h.readPump(peer)
}

func (h *Hub) readPump(peer *Peer) {
	defer func() {
		h.removePeer(peer)
		peer.Close()
	}()

	peer.conn.SetReadLimit(maxMsgBytes)
	_ = peer.conn.SetReadDeadline(time.Now().Add(pongWait))
	peer.conn.SetPongHandler(func(string) error {
		_ = peer.conn.SetReadDeadline(time.Now().Add(pongWait))
		return nil
	})

	for {
		msgType, data, err := peer.conn.ReadMessage()
		if err != nil {
			if websocket.IsUnexpectedCloseError(err, websocket.CloseGoingAway, websocket.CloseNormalClosure, websocket.CloseAbnormalClosure) {
				log.Printf("[ws] read error room=%s role=%s err=%v", peer.roomID, peer.role, err)
			}
			return
		}
		_ = peer.conn.SetReadDeadline(time.Now().Add(pongWait))

		var target *Peer
		h.mu.Lock()
		if room, ok := h.rooms[peer.roomID]; ok {
			room.lastActivity = time.Now()
			if peer.role == "device" && room.device == peer {
				target = room.viewer
			} else if peer.role == "viewer" && room.viewer == peer {
				target = room.device
			}
		}
		h.mu.Unlock()

		if target != nil {
			target.Enqueue(msgType, data)
		}
	}
}

func (h *Hub) removePeer(peer *Peer) {
	var other *Peer
	leftStatus := "viewer_left"
	if peer.role == "device" {
		leftStatus = "device_left"
	}

	h.mu.Lock()
	room, ok := h.rooms[peer.roomID]
	if ok {
		if peer.role == "device" && room.device == peer {
			room.device = nil
			other = room.viewer
		} else if peer.role == "viewer" && room.viewer == peer {
			room.viewer = nil
			other = room.device
		}
		room.lastActivity = time.Now()
		if room.device == nil && room.viewer == nil {
			delete(h.rooms, peer.roomID)
		}
	}
	h.mu.Unlock()

	if other != nil {
		other.SendJSON(map[string]any{
			"type":   "relay_status",
			"status": leftStatus,
			"room":   peer.roomID,
		})
	}
	log.Printf("[ws] left room=%s role=%s", peer.roomID, peer.role)
}

func envInt(key string, fallback int) int {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback
	}
	v, err := strconv.Atoi(raw)
	if err != nil || v <= 0 {
		return fallback
	}
	return v
}

type certReloader struct {
	certFile  string
	keyFile   string
	mu        sync.RWMutex
	cert      *tls.Certificate
	certMtime time.Time
	keyMtime  time.Time
	lastCheck time.Time
}

func newCertReloader(certFile, keyFile string) (*certReloader, error) {
	r := &certReloader{certFile: certFile, keyFile: keyFile}
	if err := r.reloadIfNeeded(true); err != nil {
		return nil, err
	}
	return r, nil
}

func (r *certReloader) reloadIfNeeded(force bool) error {
	now := time.Now()
	if !force {
		r.mu.RLock()
		recent := now.Sub(r.lastCheck) < 30*time.Second
		r.mu.RUnlock()
		if recent {
			return nil
		}
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	if !force && now.Sub(r.lastCheck) < 30*time.Second {
		return nil
	}
	r.lastCheck = now

	ci, err := os.Stat(r.certFile)
	if err != nil {
		return err
	}
	ki, err := os.Stat(r.keyFile)
	if err != nil {
		return err
	}
	if !force && r.cert != nil && ci.ModTime().Equal(r.certMtime) && ki.ModTime().Equal(r.keyMtime) {
		return nil
	}

	pair, err := tls.LoadX509KeyPair(r.certFile, r.keyFile)
	if err != nil {
		return err
	}
	r.cert = &pair
	r.certMtime = ci.ModTime()
	r.keyMtime = ki.ModTime()
	if !force {
		log.Printf("[mstore-screen-relay] reloaded TLS certificate from %s", r.certFile)
	}
	return nil
}

func (r *certReloader) GetCertificate(_ *tls.ClientHelloInfo) (*tls.Certificate, error) {
	if err := r.reloadIfNeeded(false); err != nil {
		log.Printf("[mstore-screen-relay] TLS cert reload warning: %v", err)
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.cert, nil
}

func main() {
	port := strings.TrimSpace(os.Getenv("PORT"))
	if port == "" {
		port = "8080"
	}
	maxRooms := envInt("MAX_ROOMS", 32)
	maxSessionMin := envInt("MAX_SESSION_MIN", 30)
	relaySecret := strings.TrimSpace(os.Getenv("RELAY_SECRET"))
	tlsCertFile := strings.TrimSpace(os.Getenv("TLS_CERT_FILE"))
	tlsKeyFile := strings.TrimSpace(os.Getenv("TLS_KEY_FILE"))

	backupDir := strings.TrimSpace(os.Getenv("BACKUP_DIR"))
	cfWorkerURL := strings.TrimSpace(os.Getenv("CLOUDFLARE_WORKER_URL"))
	adminSecret := strings.TrimSpace(os.Getenv("ADMIN_SECRET"))
	hmacSecret := strings.TrimSpace(os.Getenv("FCM_HMAC_SECRET"))

	backup := newBackupStore(backupDir, cfWorkerURL, adminSecret, hmacSecret)
	hub := newHub(maxRooms, time.Duration(maxSessionMin)*time.Minute, relaySecret, backup)

	stopJanitor := make(chan struct{})
	go hub.runJanitor(stopJanitor)
	// Đồng bộ đúng 1 lần duy nhất khi Box Linux khởi động (không chạy polling định kỳ tốn quota Cloudflare)
	go backup.runStartupSync()

	mux := http.NewServeMux()
	mux.HandleFunc("/", hub.handleHealth)
	mux.HandleFunc("/health", hub.handleHealth)
	mux.HandleFunc("/ws", hub.handleWS)

	// Các route dự phòng Tầng #2 (khớp 100% API của cloudflare_worker.js)
	mux.HandleFunc("/config.json", backup.handleConfig)
	mux.HandleFunc("/update.json", backup.handlePublicJsonFile("update.json"))
	mux.HandleFunc("/newfeeds.json", backup.handlePublicJsonFile("newfeeds.json"))
	mux.HandleFunc("/api/file", backup.handleApiFile)
	mux.HandleFunc("/api/config", backup.handleApiFile)
	mux.HandleFunc("/api/mirror", backup.handleApiFile)
	mux.HandleFunc("/api/rebuild", backup.handleRebuild)
	mux.HandleFunc("/api/sync-from-cf", backup.handleSyncFromCF)
	mux.HandleFunc("/api/support", backup.handleSupport)
	mux.HandleFunc("/api/report", backup.handleReport)
	mux.HandleFunc("/api/task", backup.handleTask)
	mux.HandleFunc("/api/pending", backup.handlePending)

	srv := &http.Server{
		Addr:              ":" + port,
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}

	useTLS := tlsCertFile != "" && tlsKeyFile != ""
	if useTLS {
		reloader, err := newCertReloader(tlsCertFile, tlsKeyFile)
		if err != nil {
			log.Fatalf("failed to load TLS certificate: %v", err)
		}
		srv.TLSConfig = &tls.Config{
			MinVersion:     tls.VersionTLS12,
			GetCertificate: reloader.GetCertificate,
		}
	}

	go func() {
		scheme := "http/ws"
		if useTLS {
			scheme = "https/wss"
		}
		log.Printf("[mstore-screen-relay] v%s listening on :%s (%s, maxRooms=%d, maxSession=%dm, secretRequired=%v, backupSync=%v)",
			relayVersion, port, scheme, maxRooms, maxSessionMin, relaySecret != "", cfWorkerURL != "" && adminSecret != "")
		var err error
		if useTLS {
			err = srv.ListenAndServeTLS("", "")
		} else {
			err = srv.ListenAndServe()
		}
		if err != nil && err != http.ErrServerClosed {
			log.Fatalf("server error: %v", err)
		}
	}()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	<-sigCh

	log.Printf("[mstore-screen-relay] shutting down...")
	close(stopJanitor)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = srv.Shutdown(ctx)
}
