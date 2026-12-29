package api

import (
	"bufio"
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestGzipMiddleware(t *testing.T) {
	big := strings.Repeat("0xabc,", 1000)
	h := gzipMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/empty":
			w.WriteHeader(http.StatusNoContent)
		case "/api/small":
			writeJSON(w, http.StatusNotFound, "nope")
		default:
			writeJSON(w, http.StatusOK, big)
		}
	}))
	do := func(path, enc string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("GET", path, nil)
		r.Header.Set("Accept-Encoding", enc)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}

	w := do("/api/big", "gzip, br")
	if w.Header().Get("Content-Encoding") != "gzip" {
		t.Fatal("large response not compressed")
	}
	zr, err := gzip.NewReader(w.Body)
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := io.ReadAll(zr); !strings.Contains(string(b), big) {
		t.Fatal("body did not round-trip")
	}
	for _, c := range []struct {
		path, enc string
		code      int
	}{
		{"/api/big", "", 200}, {"/api/big", "gzip;q=0", 200}, {"/other", "gzip", 200},
		{"/api/small", "gzip", 404}, {"/api/empty", "gzip", 204},
	} {
		w := do(c.path, c.enc)
		if w.Code != c.code || w.Header().Get("Content-Encoding") != "" {
			t.Errorf("%s %q: code %d, encoding %q", c.path, c.enc, w.Code, w.Header().Get("Content-Encoding"))
		}
	}
}

func dialHub(t *testing.T, maxClients int, maxAge time.Duration) (*Hub, func() (*websocket.Conn, *http.Response, error)) {
	t.Helper()
	hub := NewHub(nil, maxClients, maxAge)
	go hub.Run()
	srv := httptest.NewServer(http.HandlerFunc(hub.ServeWS))
	t.Cleanup(srv.Close)
	d := websocket.Dialer{EnableCompression: true}
	return hub, func() (*websocket.Conn, *http.Response, error) {
		return d.Dial("ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	}
}

func TestHubCompressesAndCaps(t *testing.T) {
	hub, dial := dialHub(t, 1, 0)
	c, resp, err := dial()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(resp.Header.Get("Sec-Websocket-Extensions"), "permessage-deflate") {
		t.Fatal("compression not negotiated")
	}
	want := strings.Repeat("hello ", 500)
	go func() { // registration is async; publish until the client gets one
		for range 50 {
			hub.Publish([]byte(want))
			time.Sleep(10 * time.Millisecond)
		}
	}()
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, got, err := c.ReadMessage(); err != nil || string(got) != want {
		t.Fatalf("got %d bytes, err %v", len(got), err)
	}

	if _, resp, err := dial(); err == nil || resp == nil || resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatal("second connection should be refused with 503")
	}
	c.Close()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if c2, _, err := dial(); err == nil {
			c2.Close()
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("slot not released after close")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestHubMaxAge(t *testing.T) {
	_, dial := dialHub(t, 0, 50*time.Millisecond)
	c, _, err := dial()
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, _, err := c.ReadMessage(); !websocket.IsCloseError(err, websocket.CloseGoingAway) {
		t.Fatalf("want going-away close, got %v", err)
	}
}

// The regexp suggested in .env.example must compile and tell browsers from bots.
func TestExampleBlockedUA(t *testing.T) {
	f, err := os.Open("../../.env.example")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var re *regexp.Regexp
	for sc := bufio.NewScanner(f); sc.Scan(); {
		if v, ok := strings.CutPrefix(sc.Text(), "#BLOCKED_UA="); ok {
			re = regexp.MustCompile(v)
		}
	}
	if re == nil {
		t.Fatal("no BLOCKED_UA example")
	}
	h := blockUAMiddleware(re, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	code := func(path, ua string) int {
		r := httptest.NewRequest("GET", path, nil)
		r.Header.Set("User-Agent", ua)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Code
	}
	for _, ua := range []string{
		"Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/143.0.0.0 Safari/537.36",
		"Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/19.0 Safari/605.1.15",
		"Mozilla/5.0 (iPhone; CPU iPhone OS 19_0 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Mobile/15E148",
		"Mozilla/5.0 (Windows NT 10.0; Win64; x64; rv:145.0) Gecko/20100101 Firefox/145.0",
	} {
		if c := code("/api/txs", ua); c != 200 {
			t.Errorf("browser blocked: %s", ua)
		}
	}
	for _, ua := range []string{
		"", "curl/8.10.0", "python-requests/2.32", "Mozilla/5.0",
		"Mozilla/5.0 (compatible; ShapBot/0.1.0)",
		"Mozilla/5.0 AppleWebKit/537.36 (KHTML, like Gecko) Chrome/140.0.0.0 Safari/537.36",
		"Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) HeadlessChrome/140.0.0.0 Safari/537.36",
	} {
		if c := code("/api/txs", ua); c != 403 {
			t.Errorf("bot allowed: %q", ua)
		}
	}
	if c := code("/healthz", ""); c != 200 {
		t.Errorf("healthz blocked: %d", c)
	}
}
