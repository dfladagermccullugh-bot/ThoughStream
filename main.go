// ThoughStream — a tiny shared idea board.
// Single-binary Go server: SQLite (WAL) + SSE + embedded PWA frontend.
package main

import (
	"context"
	"crypto/rand"
	"database/sql"
	"embed"
	"encoding/base32"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"io/fs"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/crypto/acme/autocert"
	_ "modernc.org/sqlite"
)

//go:embed static
var staticFS embed.FS

const (
	cookieName    = "tsid"
	maxBodyBytes  = 4096
	undoWindowSec = 60
	defaultLimit  = 200
	maxLimit      = 500
)

// Curated palette: WCAG-AA legible on the app's dark background (#0e0e10).
var palette = []string{
	"#ff7a90", "#ffb454", "#f6dc6e", "#9ce37d",
	"#5be4c5", "#7ad7ff", "#9aa7ff", "#c79dff",
	"#ff9be0", "#e8a87c", "#a3e0a3", "#d4c5a9",
}

var slugRE = regexp.MustCompile(`^[a-z0-9]{4,32}$`)

type Note struct {
	ID        int64  `json:"id"`
	ClientID  string `json:"client_id"`
	Color     string `json:"color"`
	Body      string `json:"body"`
	CreatedAt int64  `json:"created_at"`
	Mine      bool   `json:"mine,omitempty"`
	Deleted   bool   `json:"deleted,omitempty"`
}

type server struct {
	db  *sql.DB
	hub *hub
}

func main() {
	addr := flag.String("addr", ":8080", "HTTP listen address (used unless -domain is set)")
	domain := flag.String("domain", "", "If set, serve HTTPS via Let's Encrypt for this domain (also serves :80 redirect)")
	dbPath := flag.String("db", "thoughstream.db", "SQLite database path")
	certDir := flag.String("certs", "certs", "autocert cache directory")
	flag.Parse()

	db, err := openDB(*dbPath)
	if err != nil {
		log.Fatalf("open db: %v", err)
	}
	defer db.Close()

	s := &server{db: db, hub: newHub()}
	mux := s.routes()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if *domain != "" {
		if err := os.MkdirAll(*certDir, 0o700); err != nil {
			log.Fatalf("certs dir: %v", err)
		}
		m := &autocert.Manager{
			Cache:      autocert.DirCache(*certDir),
			Prompt:     autocert.AcceptTOS,
			HostPolicy: autocert.HostWhitelist(*domain),
		}
		go func() {
			h := m.HTTPHandler(nil) // serves ACME http-01 + redirects to https
			log.Println("listening :80 (ACME + redirect)")
			_ = http.ListenAndServe(":80", h)
		}()
		srv := &http.Server{
			Addr:      ":443",
			Handler:   mux,
			TLSConfig: m.TLSConfig(),
		}
		log.Printf("listening :443 (https) for %s", *domain)
		go func() { _ = srv.ListenAndServeTLS("", "") }()
		<-ctx.Done()
		shutdown(srv)
		return
	}

	srv := &http.Server{Addr: *addr, Handler: mux}
	log.Printf("listening %s (http)", *addr)
	go func() {
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatal(err)
		}
	}()
	<-ctx.Done()
	shutdown(srv)
}

func shutdown(srv *http.Server) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = srv.Shutdown(ctx)
}

// ---------- routing ----------

func (s *server) routes() http.Handler {
	mux := http.NewServeMux()

	staticSub, _ := fs.Sub(staticFS, "static")

	mux.HandleFunc("/", s.handleRoot)
	mux.HandleFunc("/r/", s.handleRoom)
	mux.HandleFunc("/api/r/", s.handleAPI)
	mux.HandleFunc("/sw.js", serveAsset(staticSub, "sw.js", "application/javascript", false))
	mux.HandleFunc("/manifest.webmanifest", serveAsset(staticSub, "manifest.webmanifest", "application/manifest+json", true))
	mux.HandleFunc("/icon.svg", serveAsset(staticSub, "icon.svg", "image/svg+xml", true))
	mux.Handle("/static/", http.StripPrefix("/static/", http.FileServer(http.FS(staticSub))))

	return s.identityMiddleware(mux)
}

func serveAsset(sub fs.FS, name, ctype string, cache bool) http.HandlerFunc {
	b, err := fs.ReadFile(sub, name)
	if err != nil {
		return func(w http.ResponseWriter, r *http.Request) { http.Error(w, "missing asset", 500) }
	}
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", ctype)
		if cache {
			w.Header().Set("Cache-Control", "public, max-age=86400")
		} else {
			w.Header().Set("Cache-Control", "no-cache")
		}
		_, _ = w.Write(b)
	}
}

func (s *server) handleRoot(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	// New visitors land on a fresh room.
	http.Redirect(w, r, "/r/"+newSlug(), http.StatusFound)
}

func (s *server) handleRoom(w http.ResponseWriter, r *http.Request) {
	slug := strings.TrimPrefix(r.URL.Path, "/r/")
	if !slugRE.MatchString(slug) {
		http.Redirect(w, r, "/r/"+newSlug(), http.StatusFound)
		return
	}
	b, err := fs.ReadFile(staticFS, "static/index.html")
	if err != nil {
		http.Error(w, "missing index", 500)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	_, _ = w.Write(b)
}

// /api/r/{slug}/{notes|stream}[/{client_id}]
func (s *server) handleAPI(w http.ResponseWriter, r *http.Request) {
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/api/r/"), "/")
	if len(parts) < 2 || !slugRE.MatchString(parts[0]) {
		http.NotFound(w, r)
		return
	}
	slug, kind := parts[0], parts[1]
	switch {
	case kind == "notes" && len(parts) == 2 && r.Method == http.MethodGet:
		s.listNotes(w, r, slug)
	case kind == "notes" && len(parts) == 2 && r.Method == http.MethodPost:
		s.postNote(w, r, slug)
	case kind == "notes" && len(parts) == 3 && r.Method == http.MethodDelete:
		s.deleteNote(w, r, slug, parts[2])
	case kind == "stream" && len(parts) == 2 && r.Method == http.MethodGet:
		s.streamNotes(w, r, slug)
	default:
		http.NotFound(w, r)
	}
}

// ---------- handlers ----------

func (s *server) listNotes(w http.ResponseWriter, r *http.Request, slug string) {
	since, _ := strconv.ParseInt(r.URL.Query().Get("since"), 10, 64)
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit <= 0 || limit > maxLimit {
		limit = defaultLimit
	}
	sid := sessionID(r)

	rows, err := s.db.QueryContext(r.Context(), `
		SELECT id, client_id, color, body, created_at,
		       (session_id = ?) AS mine,
		       (deleted_at IS NOT NULL) AS deleted
		FROM notes
		WHERE room = ? AND id > ?
		ORDER BY id DESC
		LIMIT ?`, sid, slug, since, limit)
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	defer rows.Close()

	out := []Note{}
	for rows.Next() {
		var n Note
		var mine, deleted int
		if err := rows.Scan(&n.ID, &n.ClientID, &n.Color, &n.Body, &n.CreatedAt, &mine, &deleted); err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		n.Mine = mine == 1
		n.Deleted = deleted == 1
		out = append(out, n)
	}
	// Reverse to ascending so the client can append in order.
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	writeJSON(w, out)
}

type postIn struct {
	ClientID string `json:"client_id"`
	Body     string `json:"body"`
}

func (s *server) postNote(w http.ResponseWriter, r *http.Request, slug string) {
	r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes+1024)
	var in postIn
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		http.Error(w, "bad json", 400)
		return
	}
	in.Body = strings.TrimSpace(in.Body)
	if in.Body == "" {
		http.Error(w, "empty", 400)
		return
	}
	if len(in.Body) > maxBodyBytes {
		in.Body = in.Body[:maxBodyBytes]
	}
	if !validClientID(in.ClientID) {
		http.Error(w, "bad client_id", 400)
		return
	}

	sid := sessionID(r)
	color, err := s.assignColor(r.Context(), slug, sid)
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	now := time.Now().UnixMilli()

	res, err := s.db.ExecContext(r.Context(), `
		INSERT INTO notes (client_id, room, session_id, color, body, created_at)
		VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT(client_id) DO NOTHING`,
		in.ClientID, slug, sid, color, in.Body, now)
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	ra, _ := res.RowsAffected()
	var id int64
	mine := true
	inserted := ra > 0
	if inserted {
		id, _ = res.LastInsertId()
	} else {
		// Idempotent retry: return the existing row as-is.
		var origSID string
		err := s.db.QueryRowContext(r.Context(),
			`SELECT id, session_id, color, body, created_at FROM notes WHERE client_id = ?`,
			in.ClientID).Scan(&id, &origSID, &color, &in.Body, &now)
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		mine = origSID == sid
	}

	n := Note{ID: id, ClientID: in.ClientID, Color: color, Body: in.Body, CreatedAt: now, Mine: mine}
	if inserted {
		bcast := n
		bcast.Mine = false
		if b, err := json.Marshal(bcast); err == nil {
			s.hub.publish(slug, "note", b)
		}
	}
	writeJSON(w, n)
}

func (s *server) deleteNote(w http.ResponseWriter, r *http.Request, slug, clientID string) {
	if !validClientID(clientID) {
		http.Error(w, "bad client_id", 400)
		return
	}
	sid := sessionID(r)
	cutoff := time.Now().UnixMilli() - undoWindowSec*1000
	res, err := s.db.ExecContext(r.Context(), `
		UPDATE notes SET deleted_at = ?
		WHERE client_id = ? AND room = ? AND session_id = ?
		  AND created_at >= ? AND deleted_at IS NULL`,
		time.Now().UnixMilli(), clientID, slug, sid, cutoff)
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		http.Error(w, "not allowed", 403)
		return
	}
	payload, _ := json.Marshal(map[string]string{"client_id": clientID})
	s.hub.publish(slug, "delete", payload)
	w.WriteHeader(http.StatusNoContent)
}

func (s *server) streamNotes(w http.ResponseWriter, r *http.Request, slug string) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "stream unsupported", 500)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")

	ch := s.hub.subscribe(slug)
	defer s.hub.unsubscribe(slug, ch)

	// Initial comment to open the stream and a hello so clients know it's live.
	_, _ = w.Write([]byte(": hi\n\n"))
	flusher.Flush()

	ping := time.NewTicker(25 * time.Second)
	defer ping.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case <-ping.C:
			if _, err := w.Write([]byte(": ping\n\n")); err != nil {
				return
			}
			flusher.Flush()
		case msg, ok := <-ch:
			if !ok {
				return
			}
			if _, err := w.Write(msg); err != nil {
				return
			}
			flusher.Flush()
		}
	}
}

// ---------- color assignment ----------

func (s *server) assignColor(ctx context.Context, room, sid string) (string, error) {
	// Fast path: look up existing.
	var color string
	err := s.db.QueryRowContext(ctx,
		`SELECT color FROM room_colors WHERE room = ? AND session_id = ?`, room, sid).Scan(&color)
	if err == nil {
		return color, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}

	// First write to this room — pick the next least-used color.
	rows, err := s.db.QueryContext(ctx,
		`SELECT color, COUNT(*) FROM room_colors WHERE room = ? GROUP BY color`, room)
	if err != nil {
		return "", err
	}
	used := map[string]int{}
	for rows.Next() {
		var c string
		var n int
		if err := rows.Scan(&c, &n); err == nil {
			used[c] = n
		}
	}
	rows.Close()

	pick := palette[0]
	bestCount := -1
	for _, c := range palette {
		n := used[c]
		if bestCount == -1 || n < bestCount {
			pick = c
			bestCount = n
			if n == 0 {
				break
			}
		}
	}

	// Insert; if a race already inserted one, keep theirs.
	_, err = s.db.ExecContext(ctx,
		`INSERT INTO room_colors(room, session_id, color) VALUES (?, ?, ?)
		 ON CONFLICT(room, session_id) DO NOTHING`, room, sid, pick)
	if err != nil {
		return "", err
	}
	err = s.db.QueryRowContext(ctx,
		`SELECT color FROM room_colors WHERE room = ? AND session_id = ?`, room, sid).Scan(&color)
	return color, err
}

// ---------- identity middleware ----------

type ctxKey struct{}

func (s *server) identityMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var sid string
		if c, err := r.Cookie(cookieName); err == nil && validSessionID(c.Value) {
			sid = c.Value
		} else {
			sid = newSessionID()
			http.SetCookie(w, &http.Cookie{
				Name:     cookieName,
				Value:    sid,
				Path:     "/",
				HttpOnly: true,
				SameSite: http.SameSiteLaxMode,
				Secure:   r.TLS != nil,
				MaxAge:   60 * 60 * 24 * 365 * 10,
			})
		}
		ctx := context.WithValue(r.Context(), ctxKey{}, sid)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func sessionID(r *http.Request) string {
	if v, ok := r.Context().Value(ctxKey{}).(string); ok {
		return v
	}
	return ""
}

// ---------- helpers ----------

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func newSessionID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func validSessionID(s string) bool {
	if len(s) != 32 {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

// 12-char base32 lowercase slug → 60 bits of entropy.
func newSlug() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	enc := base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(b)
	return strings.ToLower(enc)[:12]
}

func validClientID(s string) bool {
	if len(s) < 8 || len(s) > 64 {
		return false
	}
	for _, r := range s {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_') {
			return false
		}
	}
	return true
}

// ---------- DB ----------

func openDB(path string) (*sql.DB, error) {
	abs, _ := filepath.Abs(path)
	dsn := "file:" + abs + "?_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1) // SQLite is single-writer; serialize to avoid SQLITE_BUSY churn.
	if _, err := db.Exec(schema); err != nil {
		return nil, err
	}
	return db, nil
}

const schema = `
CREATE TABLE IF NOT EXISTS notes (
  id          INTEGER PRIMARY KEY AUTOINCREMENT,
  client_id   TEXT    NOT NULL UNIQUE,
  room        TEXT    NOT NULL,
  session_id  TEXT    NOT NULL,
  color       TEXT    NOT NULL,
  body        TEXT    NOT NULL,
  created_at  INTEGER NOT NULL,
  deleted_at  INTEGER
);
CREATE INDEX IF NOT EXISTS idx_notes_room_id ON notes(room, id);

CREATE TABLE IF NOT EXISTS room_colors (
  room        TEXT NOT NULL,
  session_id  TEXT NOT NULL,
  color       TEXT NOT NULL,
  PRIMARY KEY (room, session_id)
);
`

// ---------- SSE hub ----------

type hub struct {
	mu    sync.Mutex
	rooms map[string]map[chan []byte]struct{}
}

func newHub() *hub {
	return &hub{rooms: map[string]map[chan []byte]struct{}{}}
}

func (h *hub) subscribe(room string) chan []byte {
	ch := make(chan []byte, 16)
	h.mu.Lock()
	defer h.mu.Unlock()
	subs, ok := h.rooms[room]
	if !ok {
		subs = map[chan []byte]struct{}{}
		h.rooms[room] = subs
	}
	subs[ch] = struct{}{}
	return ch
}

func (h *hub) unsubscribe(room string, ch chan []byte) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if subs, ok := h.rooms[room]; ok {
		if _, exists := subs[ch]; exists {
			delete(subs, ch)
			close(ch)
		}
		if len(subs) == 0 {
			delete(h.rooms, room)
		}
	}
}

func (h *hub) publish(room, event string, payload []byte) {
	// Pre-format the SSE frame once.
	frame := []byte("event: " + event + "\ndata: " + string(payload) + "\n\n")
	h.mu.Lock()
	subs := h.rooms[room]
	chans := make([]chan []byte, 0, len(subs))
	for ch := range subs {
		chans = append(chans, ch)
	}
	h.mu.Unlock()
	for _, ch := range chans {
		select {
		case ch <- frame:
		default:
			// Slow consumer: drop. They'll catch up via /notes?since= on reconnect.
		}
	}
}
