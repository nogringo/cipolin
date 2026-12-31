package server

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"log"
	"net/http"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"time"

	"fiatjaf.com/nostr"
	"fiatjaf.com/nostr/nip42"
	"fiatjaf.com/nostr/nip77"
	"github.com/coder/websocket"
)

const (
	maxMessageSize   = 512_000
	maxAuthedPubKeys = 8
	writeTimeout     = 10 * time.Second
	pingInterval     = 30 * time.Second
	pingTimeout      = 30 * time.Second
)

type conn struct {
	srv       *Server
	ws        *websocket.Conn
	ctx       context.Context
	ip        string
	url       string
	challenge string

	mu     sync.Mutex
	authed []nostr.PubKey // most recent last
	subs   map[string]*subscription
	negs   map[string]*negSession
}

type subscription struct {
	filters  []nostr.Filter
	ctx      context.Context
	cancel   context.CancelFunc
	accepted bool // live events wait for this
}

type connKey struct{}

// AuthedPubKey returns the last pubkey that authenticated on the connection behind ctx.
func AuthedPubKey(ctx context.Context) (nostr.PubKey, bool) {
	c, ok := ctx.Value(connKey{}).(*conn)
	if !ok {
		return nostr.ZeroPK, false
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.authed) == 0 {
		return nostr.ZeroPK, false
	}
	return c.authed[len(c.authed)-1], true
}

// ClientIP returns the address of the client behind ctx, or "" if there is none.
func ClientIP(ctx context.Context) string {
	if c, ok := ctx.Value(connKey{}).(*conn); ok {
		return c.ip
	}
	return ""
}

func (s *Server) serveWebSocket(w http.ResponseWriter, r *http.Request) {
	// Web clients of any origin may use a relay.
	ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
	if err != nil {
		return
	}
	defer ws.CloseNow()
	ws.SetReadLimit(maxMessageSize)

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()

	c := &conn{
		srv:       s,
		ws:        ws,
		ip:        requestIP(r),
		url:       s.cfg.URL,
		challenge: rand.Text(),
		subs:      make(map[string]*subscription),
		negs:      make(map[string]*negSession),
	}
	if c.url == "" {
		c.url = requestURL(r)
	}
	c.ctx = context.WithValue(ctx, connKey{}, c)

	s.mu.Lock()
	s.conns[c] = struct{}{}
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.conns, c)
		s.mu.Unlock()
	}()

	go c.keepAlive()

	for {
		_, message, err := ws.Read(ctx)
		if err != nil {
			return
		}
		c.handle(string(message))
	}
}

func (c *conn) keepAlive() {
	ticker := time.NewTicker(pingInterval)
	defer ticker.Stop()

	for {
		select {
		case <-c.ctx.Done():
			return
		case <-ticker.C:
			ctx, cancel := context.WithTimeout(c.ctx, pingTimeout)
			err := c.ws.Ping(ctx)
			cancel()
			if err != nil {
				c.ws.CloseNow()
				return
			}
		}
	}
}

func (c *conn) send(message ...any) error {
	data, err := json.Marshal(message)
	if err != nil {
		return err
	}

	// Never a subscription's context: cancelling a write closes the whole connection.
	ctx, cancel := context.WithTimeout(c.ctx, writeTimeout)
	defer cancel()
	return c.ws.Write(ctx, websocket.MessageText, data)
}

// refuse sends a negative answer, preceded by the NIP-42 challenge if the client has to authenticate.
func (c *conn) refuse(reason string, message ...any) {
	if strings.HasPrefix(reason, "auth-required:") {
		c.send("AUTH", c.challenge)
	}
	c.send(append(message, reason)...)
}

// run answers a request in the background. A panic ends that request, not the process.
func (c *conn) run(answer func(), fail func(reason string)) {
	go func() {
		defer func() {
			if r := recover(); r != nil {
				log.Printf("[server] Panic while answering a request: %v\n%s", r, debug.Stack())
				fail("error: internal error")
			}
		}()
		answer()
	}()
}

func parseMessage(message string) (nostr.Envelope, error) {
	envelope, err := nostr.ParseMessage(message)
	// ParseNegMessage only accepts messages that start like this.
	if err == nostr.UnknownLabel && strings.HasPrefix(message, `["NEG-`) {
		if neg := nip77.ParseNegMessage(message); neg != nil {
			return neg, nil
		}
	}
	return envelope, err
}

func (c *conn) handle(message string) {
	envelope, err := parseMessage(message)
	if err != nil {
		c.send("NOTICE", "failed to parse message: "+err.Error())
		return
	}

	switch env := envelope.(type) {
	case *nostr.EventEnvelope:
		if ok, reason := c.publish(env.Event); ok {
			c.send("OK", env.Event.ID.Hex(), true, reason)
		} else {
			c.refuse(reason, "OK", env.Event.ID.Hex(), false)
		}
	case *nostr.ReqEnvelope:
		c.openSubscription(env.SubscriptionID, env.Filters)
	case *nostr.CloseEnvelope:
		c.closeSubscription(string(*env))
	case *nostr.CountEnvelope:
		c.count(env.SubscriptionID, env.Filter)
	case *nostr.AuthEnvelope:
		c.authenticate(env.Event)
	case *nip77.OpenEnvelope:
		c.openNegentropy(env.SubscriptionID, env.Filter, env.Message)
	case *nip77.MessageEnvelope:
		c.continueNegentropy(env.SubscriptionID, env.Message)
	case *nip77.CloseEnvelope:
		c.closeNegentropy(env.SubscriptionID)
	}
}

func (c *conn) openSubscription(id string, filters []nostr.Filter) {
	sub := &subscription{filters: filters}
	sub.ctx, sub.cancel = context.WithCancel(c.ctx)

	c.mu.Lock()
	if previous, ok := c.subs[id]; ok {
		previous.cancel()
	}
	c.subs[id] = sub
	c.mu.Unlock()

	fail := func(reason string) {
		c.mu.Lock()
		current := c.subs[id] == sub
		if current {
			delete(c.subs, id)
		}
		c.mu.Unlock()
		sub.cancel()
		if current {
			c.refuse(reason, "CLOSED", id)
		}
	}

	c.run(func() {
		for _, filter := range filters {
			if rejected, reason := c.srv.reject(sub.ctx, filter, "REQ"); rejected {
				fail(reason)
				return
			}
		}

		c.mu.Lock()
		sub.accepted = true
		c.mu.Unlock()

		for _, filter := range filters {
			for evt := range c.srv.answer(sub.ctx, filter) {
				if sub.ctx.Err() != nil || c.send("EVENT", id, evt) != nil {
					return
				}
			}
		}
		if sub.ctx.Err() == nil {
			c.send("EOSE", id)
		}
	}, fail)
}

func (c *conn) closeSubscription(id string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if sub, ok := c.subs[id]; ok {
		sub.cancel()
		delete(c.subs, id)
	}
}

func (c *conn) count(id string, filter nostr.Filter) {
	fail := func(reason string) { c.refuse(reason, "CLOSED", id) }

	c.run(func() {
		if rejected, reason := c.srv.reject(c.ctx, filter, "COUNT"); rejected {
			fail(reason)
			return
		}
		count, err := c.srv.cfg.Store.CountEvents(filter)
		if err != nil {
			fail("error: " + err.Error())
			return
		}
		c.send("COUNT", id, map[string]uint32{"count": count})
	}, fail)
}

func (c *conn) authenticate(evt nostr.Event) {
	pubkey, err := nip42.ValidateAuthEvent(evt, c.challenge, c.url)
	if err != nil {
		c.send("OK", evt.ID.Hex(), false, "invalid: "+err.Error())
		return
	}

	c.mu.Lock()
	c.authed = append(slices.DeleteFunc(c.authed, func(pk nostr.PubKey) bool { return pk == pubkey }), pubkey)
	if len(c.authed) > maxAuthedPubKeys {
		c.authed = c.authed[1:]
	}
	c.mu.Unlock()
	c.send("OK", evt.ID.Hex(), true, "")
}

func (c *conn) isAuthed(pubkey nostr.PubKey) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Contains(c.authed, pubkey)
}
