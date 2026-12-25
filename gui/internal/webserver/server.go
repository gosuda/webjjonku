//go:build !js

// Package webserver serves the control panel to a browser on this computer.
package webserver

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"mime"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"gosuda.org/webjjonku/gui/internal/plex"
	"gosuda.org/webjjonku/gui/internal/webclient"
	api "gosuda.org/webjjonku/internal/controlapi"
	"gosuda.org/webjjonku/internal/transport"
)

const (
	maxBody      = 1 << 20
	sessionLimit = 12 * time.Hour // without use
	ioLimit      = time.Minute    // to receive a request, and to send its answer
)

// Options says how the server starts.
type Options struct {
	Port int // 0 selects a free port
	// Profile and Language are the first ones that a browser shows.
	Profile, Language string
	// Announce receives a new sign-in link at the start and after each use of a link.
	Announce func(link string)
}

// Server answers on 127.0.0.1 only. There is no way to select another address.
type Server struct {
	api      api.API
	opts     Options
	files    fs.FS
	font     func() (data []byte, face int, ok bool)
	listener net.Listener
	host     string // the only Host that a request may name
	now      func() time.Time
	ioLimit  time.Duration

	mu       sync.Mutex
	token    [sha256.Size]byte
	sessions map[[sha256.Size]byte]time.Time // the last use
}

// Listen takes the port. Serve then answers.
func Listen(service api.API, opts Options) (*Server, error) {
	files, err := pageFiles(embedded)
	if err != nil {
		return nil, err
	}
	return listen(service, opts, files)
}

func listen(service api.API, opts Options, files fs.FS) (*Server, error) {
	l, err := net.Listen("tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(opts.Port)))
	if err != nil {
		return nil, err
	}
	return &Server{
		api: service, opts: opts, files: files, font: uiFont, listener: l,
		host: strings.TrimSuffix(l.Addr().String(), ":80"), // a browser leaves out the usual port
		now:  time.Now, ioLimit: ioLimit, sessions: map[[sha256.Size]byte]time.Time{},
	}, nil
}

// Serve answers until ctx ends.
func (s *Server) Serve(ctx context.Context) error {
	srv := &http.Server{
		Handler:           s.handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       s.ioLimit,
		WriteTimeout:      s.ioLimit,
		IdleTimeout:       2 * time.Minute,
	}
	stop := context.AfterFunc(ctx, func() { _ = srv.Close() })
	defer stop()
	s.newLink()
	if err := srv.Serve(s.listener); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// newLink replaces the token, which is valid for one sign-in.
func (s *Server) newLink() {
	token := rand.Text() + rand.Text()
	s.mu.Lock()
	s.token = sha256.Sum256([]byte(token))
	s.mu.Unlock()
	s.opts.Announce("http://" + s.host + "/#t=" + token)
}

func (s *Server) handler() http.Handler {
	mux := http.NewServeMux()
	mux.Handle("GET /", http.FileServerFS(s.files))
	mux.HandleFunc("GET /"+wasmFile, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/wasm")
		w.Header().Set("Content-Encoding", "gzip")
		http.ServeFileFS(w, r, s.files, wasmFile)
	})
	mux.HandleFunc("GET /font/ui", s.sendFont)
	for _, name := range plex.Names() {
		mux.HandleFunc("GET /font/"+name, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "font/ttf")
			_, _ = w.Write(plex.Read(name)) // the browser is gone if this fails
		})
	}
	mux.HandleFunc("POST /api/session", s.signIn)
	mux.HandleFunc("POST /api/{call}", s.answer)
	return s.guard(mux)
}

// policy allows only what this server sends. Go needs the permission for wasm, and the
// text input of ggui calls eval.
const policy = "default-src 'none'; script-src 'self' 'wasm-unsafe-eval' 'unsafe-eval'; style-src 'self'; " +
	"connect-src 'self'; img-src 'self' data: blob:; base-uri 'none'; form-action 'none'; frame-ancestors 'none'"

// guard refuses every request that does not come from a page of this server on this computer.
func (s *Server) guard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", policy)
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Cache-Control", "no-cache")
		origin := r.Header.Get("Origin")
		if r.Host != s.host || transport.HasProxyHeaders(r) || (origin != "" && origin != "http://"+s.host) {
			http.Error(w, "Open the address that webjjonku-gui prints, on the same computer.", http.StatusForbidden)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/api/") {
			h.Set("Cache-Control", "no-store")
			if kind, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); r.Method == http.MethodPost && kind != "application/json" {
				http.Error(w, "The body must be JSON.", http.StatusUnsupportedMediaType)
				return
			}
			r.Body = http.MaxBytesReader(w, r.Body, maxBody)
		}
		next.ServeHTTP(w, r)
	})
}

// read decodes the body, or answers with the reason why it cannot.
func read(w http.ResponseWriter, r *http.Request, into any) bool {
	data, err := io.ReadAll(r.Body)
	if _, tooLarge := errors.AsType[*http.MaxBytesError](err); tooLarge {
		http.Error(w, "The request is too large.", http.StatusRequestEntityTooLarge)
		return false
	}
	if err == nil {
		err = json.Unmarshal(data, into)
	}
	if err != nil {
		http.Error(w, "The request is not correct JSON.", http.StatusBadRequest)
		return false
	}
	return true
}

func send(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v) // the browser is gone if this fails
}

// signIn exchanges the token of the link for a session.
func (s *Server) signIn(w http.ResponseWriter, r *http.Request) {
	var in struct{ Token string }
	if !read(w, r, &in) {
		return
	}
	given, session := sha256.Sum256([]byte(in.Token)), rand.Text()+rand.Text()
	s.mu.Lock()
	ok := subtle.ConstantTimeCompare(given[:], s.token[:]) == 1
	if ok {
		s.token = [sha256.Size]byte{} // no text has this hash, so a second use fails
		for id, used := range s.sessions {
			if s.now().Sub(used) > sessionLimit {
				delete(s.sessions, id)
			}
		}
		s.sessions[sha256.Sum256([]byte(session))] = s.now()
	}
	s.mu.Unlock()
	if !ok {
		http.Error(w, "This link was used before, or it is old.", http.StatusUnauthorized)
		return
	}
	s.newLink()
	send(w, http.StatusOK, map[string]string{"session": session, "profile": s.opts.Profile, "language": s.opts.Language})
}

func (s *Server) signedIn(r *http.Request) bool {
	secret, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	id := sha256.Sum256([]byte(secret))
	s.mu.Lock()
	defer s.mu.Unlock()
	used, known := s.sessions[id]
	if !ok || !known || s.now().Sub(used) > sessionLimit {
		delete(s.sessions, id)
		return false
	}
	s.sessions[id] = s.now()
	return true
}

// answer runs one call of the control service.
func (s *Server) answer(w http.ResponseWriter, r *http.Request) {
	if !s.signedIn(r) {
		http.Error(w, "The session ended.", http.StatusUnauthorized)
		return
	}
	call, ok := calls[r.PathValue("call")]
	if !ok {
		http.NotFound(w, r)
		return
	}
	var args webclient.Request
	if !read(w, r, &args) {
		return
	}
	// Each operation has its own limits, and it can wait for another one. The limits of the
	// connection would end it, and the browser would not learn why.
	conn := http.NewResponseController(w)
	_ = conn.SetWriteDeadline(time.Time{})
	out, err := call(r.Context(), s.api, args)
	_ = conn.SetWriteDeadline(time.Now().Add(s.ioLimit)) // the browser is gone if this fails
	if known, ok := errors.AsType[*api.Error](err); ok {
		send(w, http.StatusUnprocessableEntity, known)
	} else if err != nil {
		send(w, http.StatusInternalServerError, api.Error{Code: api.CodeInternal, Message: err.Error()})
	} else {
		send(w, http.StatusOK, out)
	}
}

func (s *Server) sendFont(w http.ResponseWriter, _ *http.Request) {
	data, face, ok := s.font()
	if !ok {
		http.Error(w, "This computer has no font with Korean letters.", http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "font/sfnt")
	w.Header().Set("X-Font-Index", strconv.Itoa(face))
	_, _ = w.Write(data) // the browser is gone if this fails
}
