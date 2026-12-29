package api

import (
	"net/http"
	"net/url"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
	"github.com/rs/zerolog/log"
)

const (
	clientSendBuf = 256
	writeTimeout  = 10 * time.Second
	pingInterval  = 30 * time.Second
)

// Helloer produces the snapshot frame sent to each newly connected client.
type Helloer interface {
	Hello() []byte
}

type client struct {
	conn *websocket.Conn
	send chan *websocket.PreparedMessage
}

type Hub struct {
	upgrader   websocket.Upgrader
	maxClients int           // 0 = unlimited
	maxAge     time.Duration // 0 = unlimited
	open       atomic.Int64  // upgraded or upgrading connections

	mu      sync.RWMutex
	clients map[*client]struct{}

	register   chan *client
	unregister chan *client
	broadcast  chan *websocket.PreparedMessage

	hello Helloer
}

func NewHub(allowOrigins []string, maxClients int, maxAge time.Duration) *Hub {
	oc := newOriginChecker(allowOrigins)
	return &Hub{
		upgrader: websocket.Upgrader{
			CheckOrigin:     checkOrigin(oc),
			ReadBufferSize:  1024,
			WriteBufferSize: 16 * 1024,
			// permessage-deflate. Broadcasts are PreparedMessages, so each
			// frame is compressed once and shared by all clients.
			EnableCompression: true,
		},
		maxClients: maxClients,
		maxAge:     maxAge,
		clients:    make(map[*client]struct{}),
		register:   make(chan *client, 16),
		unregister: make(chan *client, 16),
		broadcast:  make(chan *websocket.PreparedMessage, 256),
	}
}

// checkOrigin guards WebSocket upgrades. With no allowlist any origin is
// accepted (same-origin in prod, Vite proxy in dev). With an allowlist it
// permits listed origins plus same-origin requests; non-browser clients that
// send no Origin header are always allowed.
func checkOrigin(oc originChecker) func(*http.Request) bool {
	return func(r *http.Request) bool {
		origin := r.Header.Get("Origin")
		if origin == "" || oc.allows(origin) {
			return true
		}
		// Same-origin: the Origin host matches the request host.
		if u, err := url.Parse(origin); err == nil && u.Host == r.Host {
			return true
		}
		return false
	}
}

func (h *Hub) SetHelloer(s Helloer) { h.hello = s }

func (h *Hub) Run() {
	for {
		select {
		case c := <-h.register:
			h.mu.Lock()
			h.clients[c] = struct{}{}
			h.mu.Unlock()
			if h.hello != nil {
				if pm, err := prepare(h.hello.Hello()); err == nil {
					select {
					case c.send <- pm:
					default:
					}
				}
			}
		case c := <-h.unregister:
			h.mu.Lock()
			if _, ok := h.clients[c]; ok {
				delete(h.clients, c)
				close(c.send)
			}
			h.mu.Unlock()
		case msg := <-h.broadcast:
			h.mu.RLock()
			for c := range h.clients {
				select {
				case c.send <- msg:
				default:
					// client is slow; drop it to keep the broadcast moving
					go h.kick(c)
				}
			}
			h.mu.RUnlock()
		}
	}
}

func (h *Hub) kick(c *client) {
	select {
	case h.unregister <- c:
	default:
	}
}

func prepare(msg []byte) (*websocket.PreparedMessage, error) {
	return websocket.NewPreparedMessage(websocket.TextMessage, msg)
}

func (h *Hub) Publish(msg []byte) {
	pm, err := prepare(msg)
	if err != nil {
		log.Error().Err(err).Msg("prepare broadcast frame failed")
		return
	}
	select {
	case h.broadcast <- pm:
	default:
		log.Warn().Msg("broadcast queue full; dropping frame")
	}
}

func (h *Hub) ServeWS(w http.ResponseWriter, r *http.Request) {
	if n := h.open.Add(1); h.maxClients > 0 && n > int64(h.maxClients) {
		h.open.Add(-1)
		http.Error(w, "too many live connections", http.StatusServiceUnavailable)
		return
	}
	conn, err := h.upgrader.Upgrade(w, r, nil)
	if err != nil {
		h.open.Add(-1)
		return
	}
	c := &client{conn: conn, send: make(chan *websocket.PreparedMessage, clientSendBuf)}
	h.register <- c
	go h.writePump(c)
	go h.readPump(c)
}

func (h *Hub) writePump(c *client) {
	ticker := time.NewTicker(pingInterval)
	var expired <-chan time.Time // nil (never fires) without a max age
	if h.maxAge > 0 {
		t := time.NewTimer(h.maxAge)
		defer t.Stop()
		expired = t.C
	}
	defer func() {
		ticker.Stop()
		c.conn.Close()
	}()
	for {
		select {
		case msg, ok := <-c.send:
			if !ok {
				_ = c.conn.WriteMessage(websocket.CloseMessage, nil)
				return
			}
			_ = c.conn.SetWriteDeadline(time.Now().Add(writeTimeout))
			if err := c.conn.WritePreparedMessage(msg); err != nil {
				return
			}
		case <-expired:
			// Real pages reconnect on their own; abandoned ones are freed.
			_ = c.conn.WriteControl(websocket.CloseMessage,
				websocket.FormatCloseMessage(websocket.CloseGoingAway, "max connection age"),
				time.Now().Add(writeTimeout))
			return
		case <-ticker.C:
			_ = c.conn.SetWriteDeadline(time.Now().Add(writeTimeout))
			if err := c.conn.WriteMessage(websocket.PingMessage, nil); err != nil {
				return
			}
		}
	}
}

func (h *Hub) readPump(c *client) {
	defer func() {
		h.unregister <- c
		c.conn.Close()
		h.open.Add(-1)
	}()
	c.conn.SetReadLimit(1024)
	for {
		if _, _, err := c.conn.ReadMessage(); err != nil {
			return
		}
	}
}
