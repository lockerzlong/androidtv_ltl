package main

import (
	"context"
	"crypto/subtle"
	"crypto/tls"
	"encoding/json"
	"log"
	"net/http"
	"os"
	"os/signal"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/gorilla/websocket"
)

const (
	relayVersion       = "1.0.0"
	maxMsgBytes  int64 = 2 * 1024 * 1024 // 2 MB max per WS frame
	writeWait          = 10 * time.Second
	pongWait           = 60 * time.Second
	pingPeriod         = 20 * time.Second
	sendBufSize        = 64
	unpairedTTL        = 3 * time.Minute
)

var (
	validRoomRe = regexp.MustCompile(`^[a-zA-Z0-9_-]{4,64}$`)
	upgrader    = websocket.Upgrader{
		ReadBufferSize:  64 * 1024,
		WriteBufferSize: 64 * 1024,
		CheckOrigin:     func(r *http.Request) bool { return true },
	}
)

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
		// Video frame: non-blocking drop if viewer is too slow to keep latency low and RAM flat.
		select {
		case <-p.done:
			return false
		case p.send <- msg:
			return true
		default:
			return false
		}
	}
	// Text/JSON control message: brief wait so control commands are rarely dropped.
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
}

func newHub(maxRooms int, maxSessionTTL time.Duration, relaySecret string) *Hub {
	return &Hub{
		rooms:         make(map[string]*Room),
		maxRooms:      maxRooms,
		maxSessionTTL: maxSessionTTL,
		relaySecret:   relaySecret,
		startedAt:     time.Now(),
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
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	h.mu.Lock()
	activeRooms := len(h.rooms)
	h.mu.Unlock()

	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodHead {
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]any{
		"ok":          true,
		"service":     "mstore-screen-relay",
		"version":     relayVersion,
		"activeRooms": activeRooms,
		"uptimeSec":   int64(time.Since(h.startedAt).Seconds()),
	})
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

	// Validate room token & capacity BEFORE upgrading to WebSocket.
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

	hub := newHub(maxRooms, time.Duration(maxSessionMin)*time.Minute, relaySecret)
	stopJanitor := make(chan struct{})
	go hub.runJanitor(stopJanitor)

	mux := http.NewServeMux()
	mux.HandleFunc("/", hub.handleHealth)
	mux.HandleFunc("/health", hub.handleHealth)
	mux.HandleFunc("/ws", hub.handleWS)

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
		log.Printf("[mstore-screen-relay] v%s listening on :%s (%s, maxRooms=%d, maxSession=%dm, secretRequired=%v)",
			relayVersion, port, scheme, maxRooms, maxSessionMin, relaySecret != "")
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
