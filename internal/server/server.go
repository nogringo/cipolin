// Package server is the relay itself: the Nostr protocol over WebSocket, on top of an event store.
package server

import (
	"context"
	"encoding/json"
	"iter"
	"log"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"fiatjaf.com/nostr"
	"fiatjaf.com/nostr/eventstore"
	"fiatjaf.com/nostr/nip11"
	"fiatjaf.com/nostr/nip40"
)

const purgeInterval = time.Hour

type Config struct {
	Info  nip11.RelayInformationDocument
	Store eventstore.Store

	// URL is the relay URL that NIP-42 events must name. If empty, it is derived from each request.
	URL string

	// Compute returns events generated on demand for a REQ filter. They are sent before the stored ones.
	Compute func(ctx context.Context, filter nostr.Filter) iter.Seq[nostr.Event]

	// SkipStore reports whether Compute alone answers a REQ filter.
	SkipStore func(filter nostr.Filter) bool

	// Reject refuses a filter with a reason. requestType is "REQ" (also used for NIP-77) or "COUNT".
	Reject func(ctx context.Context, filter nostr.Filter, requestType string) (reject bool, reason string)
}

type Server struct {
	cfg      Config
	pageSize int

	mu    sync.RWMutex
	conns map[*conn]struct{}
}

func New(cfg Config) *Server {
	return &Server{cfg: cfg, pageSize: defaultPageSize, conns: make(map[*conn]struct{})}
}

// Handles reports whether a request is for the relay, as opposed to a regular HTTP endpoint.
func (s *Server) Handles(r *http.Request) bool {
	return isWebSocket(r) || r.Method == http.MethodOptions ||
		strings.Contains(r.Header.Get("Accept"), "application/nostr+json")
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if isWebSocket(r) {
		s.serveWebSocket(w, r)
		return
	}

	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Access-Control-Allow-Headers", "*")
	w.Header().Set("Access-Control-Allow-Methods", "GET, HEAD, OPTIONS")
	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusNoContent)
		return
	}

	w.Header().Set("Content-Type", "application/nostr+json")
	json.NewEncoder(w).Encode(s.cfg.Info)
}

// PurgeExpired deletes expired events (NIP-40) now, then every hour until ctx is done.
func (s *Server) PurgeExpired(ctx context.Context) {
	ticker := time.NewTicker(purgeInterval)
	defer ticker.Stop()

	for {
		s.purgeExpired()

		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (s *Server) purgeExpired() {
	var expired []nostr.ID
	for evt := range s.stored(nostr.Filter{}) {
		if isExpired(evt) {
			expired = append(expired, evt.ID)
		}
	}

	for _, id := range expired {
		if err := s.cfg.Store.DeleteEvent(id); err != nil {
			log.Printf("[server] Failed to delete expired event %s: %v", id.Hex(), err)
		}
	}
}

func isExpired(evt nostr.Event) bool {
	expiration := nip40.GetExpiration(evt.Tags)
	return expiration > 0 && expiration <= nostr.Now()
}

func (s *Server) reject(ctx context.Context, filter nostr.Filter, requestType string) (bool, string) {
	if s.cfg.Reject == nil {
		return false, ""
	}
	rejected, reason := s.cfg.Reject(ctx, filter, requestType)
	return rejected, nostr.NormalizeOKMessage(reason, "blocked")
}

// answer returns the events that a REQ filter gets before EOSE.
func (s *Server) answer(ctx context.Context, filter nostr.Filter) iter.Seq[nostr.Event] {
	return func(yield func(nostr.Event) bool) {
		if filter.LimitZero {
			return
		}

		if s.cfg.Compute != nil {
			for evt := range s.cfg.Compute(ctx, filter) {
				if !yield(evt) {
					return
				}
			}
		}

		if s.cfg.SkipStore != nil && s.cfg.SkipStore(filter) {
			return
		}
		for evt := range s.stored(filter) {
			if !isExpired(evt) && !yield(evt) {
				return
			}
		}
	}
}

// broadcast sends an event to the matching subscriptions and returns how many there are.
func (s *Server) broadcast(evt nostr.Event) int {
	type target struct {
		conn *conn
		id   string
	}
	var targets []target

	s.mu.RLock()
	for c := range s.conns {
		c.mu.Lock()
		for id, sub := range c.subs {
			if sub.accepted && slices.ContainsFunc(sub.filters, func(f nostr.Filter) bool { return f.Matches(evt) }) {
				targets = append(targets, target{c, id})
			}
		}
		c.mu.Unlock()
	}
	s.mu.RUnlock()

	go func() {
		for _, t := range targets {
			t.conn.send("EVENT", t.id, evt)
		}
	}()

	return len(targets)
}

func isWebSocket(r *http.Request) bool {
	return strings.EqualFold(r.Header.Get("Upgrade"), "websocket")
}

// requestURL guesses the URL that the client used, possibly through a reverse proxy.
func requestURL(r *http.Request) string {
	host := r.Header.Get("X-Forwarded-Host")
	if host == "" {
		host = r.Host
	}

	scheme := "wss"
	switch r.Header.Get("X-Forwarded-Proto") {
	case "https", "wss":
	case "http", "ws":
		scheme = "ws"
	default:
		_, _, err := net.SplitHostPort(host)
		if r.TLS == nil && (err == nil || host == "localhost" || net.ParseIP(host) != nil) {
			scheme = "ws"
		}
	}

	return scheme + "://" + host + r.URL.Path
}

// requestIP returns the first public address of X-Forwarded-For, or the address of the peer.
func requestIP(r *http.Request) string {
	for _, v := range strings.Split(r.Header.Get("X-Forwarded-For"), ",") {
		if ip := net.ParseIP(strings.TrimSpace(v)); ip != nil && ip.IsGlobalUnicast() && !ip.IsPrivate() {
			return ip.String()
		}
	}
	host, _, _ := net.SplitHostPort(r.RemoteAddr)
	return host
}
