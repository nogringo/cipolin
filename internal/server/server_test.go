package server

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"iter"
	"log"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"fiatjaf.com/nostr"
	"fiatjaf.com/nostr/eventstore/boltdb"
	"fiatjaf.com/nostr/nip11"
	"fiatjaf.com/nostr/nip42"
	"fiatjaf.com/nostr/nip77/negentropy"
	"fiatjaf.com/nostr/nip77/negentropy/storage/vector"
	"github.com/coder/websocket"
)

func TestMain(m *testing.M) {
	log.SetOutput(io.Discard)
	os.Exit(m.Run())
}

func newStore(t *testing.T) *boltdb.BoltBackend {
	t.Helper()
	store := &boltdb.BoltBackend{Path: filepath.Join(t.TempDir(), "db")}
	if err := store.Init(); err != nil {
		t.Fatal(err)
	}
	store.DB.NoSync = true
	t.Cleanup(store.Close)
	return store
}

func start(t *testing.T, cfg Config) (srv *Server, url string) {
	t.Helper()
	if cfg.Store == nil {
		cfg.Store = newStore(t)
	}
	srv = New(cfg)
	ts := httptest.NewServer(srv)
	t.Cleanup(ts.Close)
	return srv, "ws" + strings.TrimPrefix(ts.URL, "http")
}

type client struct {
	t  *testing.T
	ws *websocket.Conn
}

func dial(t *testing.T, url string) *client {
	t.Helper()
	ws, _, err := websocket.Dial(t.Context(), url, nil)
	if err != nil {
		t.Fatal(err)
	}
	ws.SetReadLimit(-1)
	t.Cleanup(func() { ws.CloseNow() })
	return &client{t, ws}
}

func (c *client) raw(message string) {
	c.t.Helper()
	if err := c.ws.Write(c.t.Context(), websocket.MessageText, []byte(message)); err != nil {
		c.t.Fatal(err)
	}
}

func (c *client) send(message ...any) {
	c.t.Helper()
	data, err := json.Marshal(message)
	if err != nil {
		c.t.Fatal(err)
	}
	c.raw(string(data))
}

func (c *client) read() []any {
	c.t.Helper()
	ctx, cancel := context.WithTimeout(c.t.Context(), 5*time.Second)
	defer cancel()
	_, data, err := c.ws.Read(ctx)
	if err != nil {
		c.t.Fatalf("no message: %v", err)
	}
	var message []any
	if err := json.Unmarshal(data, &message); err != nil {
		c.t.Fatalf("invalid JSON %s: %v", data, err)
	}
	return message
}

// expect reads one message and compares its first elements. nil matches anything.
func (c *client) expect(want ...any) []any {
	c.t.Helper()
	got := c.read()
	for i, w := range want {
		if i >= len(got) || w != nil && fmt.Sprint(w) != fmt.Sprint(got[i]) {
			c.t.Fatalf("got %v, want %v", got, want)
		}
	}
	return got
}

func (c *client) publish(evt nostr.Event, ok bool, prefix string) {
	c.t.Helper()
	c.send("EVENT", evt)
	got := c.expect("OK", evt.ID.Hex(), ok)
	if !strings.HasPrefix(got[3].(string), prefix) {
		c.t.Fatalf("got reason %q, want %q", got[3], prefix)
	}
}

// query returns the ids received before EOSE.
func (c *client) query(filter nostr.Filter) []string {
	c.t.Helper()
	c.send("REQ", "query", filter)
	defer c.send("CLOSE", "query")
	ids := []string{}
	for {
		message := c.read()
		if message[0] == "EOSE" {
			return ids
		}
		if message[0] != "EVENT" {
			c.t.Fatalf("unexpected %v", message)
		}
		ids = append(ids, message[2].(map[string]any)["id"].(string))
	}
}

func (c *client) expectStored(evt nostr.Event, stored bool) {
	c.t.Helper()
	if got := len(c.query(nostr.Filter{IDs: []nostr.ID{evt.ID}})) == 1; got != stored {
		c.t.Fatalf("stored = %t, want %t", got, stored)
	}
}

func sign(sk nostr.SecretKey, kind nostr.Kind, createdAt nostr.Timestamp, tags ...nostr.Tag) nostr.Event {
	evt := nostr.Event{Kind: kind, CreatedAt: createdAt, Tags: tags, Content: `<b>"é"</b>`}
	evt.Sign(sk)
	return evt
}

func TestSubscription(t *testing.T) {
	t.Parallel()
	_, url := start(t, Config{})
	a, b := dial(t, url), dial(t, url)
	sk, now := nostr.Generate(), nostr.Now()

	stored := sign(sk, 1, now-10)
	a.publish(stored, true, "")
	a.publish(stored, true, "duplicate:")

	const id = `quote " and \ backslash`
	b.send("REQ", id, nostr.Filter{Kinds: []nostr.Kind{1}}, nostr.Filter{Kinds: []nostr.Kind{7}})
	got := b.expect("EVENT", id)[2].(map[string]any)
	if got["id"] != stored.ID.Hex() || got["content"] != stored.Content {
		t.Fatalf("got %v", got)
	}
	b.expect("EOSE", id)

	a.publish(sign(sk, 30000, now, nostr.Tag{"d", "x"}), true, "")
	live := sign(sk, 7, now)
	a.publish(live, true, "")
	if got := b.expect("EVENT", id)[2].(map[string]any)["id"]; got != live.ID.Hex() {
		t.Fatalf("got %v", got)
	}

	b.send("CLOSE", id)
	b.send("REQ", "new", nostr.Filter{LimitZero: true})
	b.expect("EOSE", "new")
	last := sign(sk, 1, now)
	a.publish(last, true, "")
	b.expect("EVENT", "new")
}

func TestCloseStopsCompute(t *testing.T) {
	t.Parallel()
	stopped := make(chan struct{})
	evt := sign(nostr.Generate(), 30382, nostr.Now())
	_, url := start(t, Config{
		SkipStore: func(nostr.Filter) bool { return true },
		Compute: func(ctx context.Context, _ nostr.Filter) iter.Seq[nostr.Event] {
			return func(yield func(nostr.Event) bool) {
				yield(evt)
				<-ctx.Done()
				close(stopped)
			}
		},
	})
	c := dial(t, url)
	c.send("REQ", "x", nostr.Filter{Kinds: []nostr.Kind{30382}})
	c.expect("EVENT", "x")
	c.send("CLOSE", "x")
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("still running after CLOSE")
	}
}

func TestBadInputKeepsServerAlive(t *testing.T) {
	t.Parallel()
	_, url := start(t, Config{
		Compute: func(context.Context, nostr.Filter) iter.Seq[nostr.Event] { panic("bug") },
	})
	for _, message := range []string{`","`, ``, `[`, `[]`, `{}`, `["REQ"]`, `["NEG-`, `["NEG-",`, `["NEG-MSG","x"]`, `["AUTH","x"]`, `["EVENT",{}]`, `["NEG-OPEN","x",{},"zz"]`} {
		c := dial(t, url)
		c.raw(message)
		c.read()
	}

	c := dial(t, url)
	c.send("REQ", "x", nostr.Filter{Kinds: []nostr.Kind{1}})
	c.expect("CLOSED", "x", "error: internal error")
	c.send("COUNT", "y", nostr.Filter{Kinds: []nostr.Kind{1}})
	c.expect("COUNT", "y", map[string]any{"count": 0})
}

func TestAuth(t *testing.T) {
	t.Parallel()
	const relayURL = "wss://relay.example.com"
	_, url := start(t, Config{
		URL: relayURL,
		Reject: func(ctx context.Context, _ nostr.Filter, _ string) (bool, string) {
			if ClientIP(ctx) != "127.0.0.1" {
				return true, "unexpected address"
			}
			_, ok := AuthedPubKey(ctx)
			return !ok, "auth-required: please"
		},
	})
	c := dial(t, url)
	filter := nostr.Filter{Kinds: []nostr.Kind{1}}

	c.send("REQ", "x", filter)
	challenge := c.expect("AUTH")[1].(string)
	c.expect("CLOSED", "x", "auth-required: please")
	c.send("COUNT", "x", filter)
	c.expect("AUTH", challenge)
	c.expect("CLOSED", "x", "auth-required: please")
	c.send("NEG-OPEN", "x", filter, "61")
	c.expect("AUTH", challenge)
	c.expect("NEG-ERR", "x", "auth-required: please")

	auth := func(sk nostr.SecretKey, url string, ok bool) {
		t.Helper()
		evt := nip42.CreateUnsignedAuthEvent(challenge, sk.Public(), url)
		evt.Sign(sk)
		c.send("AUTH", evt)
		c.expect("OK", evt.ID.Hex(), ok)
	}
	first, second := nostr.Generate(), nostr.Generate()
	protected := sign(first, 1, nostr.Now(), nostr.Tag{"-"})

	auth(first, "wss://evil.example.com", false)
	c.send("EVENT", protected)
	c.expect("AUTH", challenge)
	c.expect("OK", protected.ID.Hex(), false)

	auth(first, relayURL+"/", true)
	auth(second, relayURL, true)
	c.publish(protected, true, "")
	c.send("COUNT", "x", filter)
	c.expect("COUNT", "x", map[string]any{"count": 1})
}

func TestRequestURL(t *testing.T) {
	t.Parallel()
	for _, test := range []struct{ host, proto, want string }{
		{"localhost:3334", "", "ws://localhost:3334/"},
		{"192.168.1.2", "", "ws://192.168.1.2/"},
		{"relay.example.com", "", "wss://relay.example.com/"},
		{"relay.example.com", "http", "ws://relay.example.com/"},
		{"relay.example.com:8443", "https", "wss://relay.example.com:8443/"},
	} {
		r := httptest.NewRequest("GET", "/", nil)
		r.Host = test.host
		r.Header.Set("X-Forwarded-Proto", test.proto)
		if got := requestURL(r); got != test.want {
			t.Errorf("got %s, want %s", got, test.want)
		}
	}
}

func TestPublishRules(t *testing.T) {
	t.Parallel()
	_, url := start(t, Config{})
	c := dial(t, url)
	sk, now := nostr.Generate(), nostr.Now()

	forged := sign(sk, 1, now)
	forged.Content = "changed"
	c.publish(forged, false, "invalid: id")
	forged.ID = forged.GetID()
	c.publish(forged, false, "invalid: signature")

	c.publish(sign(sk, 1, now-25*3600), false, "invalid: event too old")
	c.publish(sign(sk, 1, now+3*3600), false, "invalid: event too much in the future")
	c.publish(sign(sk, 1, now, nostr.Tag{"expiration", fmt.Sprint(now - 1)}), false, "invalid: event has expired")
	c.publish(sign(sk, nostr.KindClientAuthentication, now), false, "invalid:")
	c.publish(sign(sk, 20001, now), false, "mute:")

	recent, old := sign(sk, 0, now), sign(sk, 0, now-10)
	c.publish(recent, true, "")
	c.publish(old, false, "blocked: a newer version")
	c.expectStored(recent, true)
	c.expectStored(old, false)

	// Kinds from 40000 are not replaceable.
	c.publish(sign(sk, 40001, now-1), true, "")
	c.publish(sign(sk, 40001, now), true, "")
	if got := len(c.query(nostr.Filter{Kinds: []nostr.Kind{40001}})); got != 2 {
		t.Fatalf("got %d events, want 2", got)
	}
}

func TestDeletion(t *testing.T) {
	t.Parallel()
	_, url := start(t, Config{})
	c := dial(t, url)
	author, other, now := nostr.Generate(), nostr.Generate(), nostr.Now()

	note := sign(author, 1, now)
	article := sign(author, 30023, now-5, nostr.Tag{"d", "a:b"})
	profile := sign(author, 0, now-5)
	wrap := sign(nostr.Generate(), nostr.KindGiftWrap, now, nostr.Tag{"p", author.Public().Hex()})
	all := []nostr.Event{note, article, profile, wrap}
	for _, evt := range all {
		c.publish(evt, true, "")
	}

	request := func(sk nostr.SecretKey) nostr.Event {
		pubkey := author.Public().Hex()
		return sign(sk, nostr.KindDeletion, now,
			nostr.Tag{"e", "not an id"},
			nostr.Tag{"e", note.ID.Hex()},
			nostr.Tag{"a", "30023:" + pubkey + ":a:b"},
			nostr.Tag{"a", "0:" + pubkey + ":"},
			nostr.Tag{"e", wrap.ID.Hex()},
		)
	}

	c.publish(request(other), true, "")
	for _, evt := range all {
		c.expectStored(evt, true)
	}

	c.publish(request(author), true, "")
	for _, evt := range all {
		c.expectStored(evt, false)
		c.publish(evt, false, "blocked: a deletion request")
	}

	c.publish(sign(author, 30023, now+1, nostr.Tag{"d", "a:b"}), true, "")
}

func TestExpiration(t *testing.T) {
	t.Parallel()
	store := newStore(t)
	srv, url := start(t, Config{Store: store})
	sk, now := nostr.Generate(), nostr.Now()
	expired := sign(sk, 1, now-10, nostr.Tag{"expiration", fmt.Sprint(now - 5)})
	kept := sign(sk, 1, now-10, nostr.Tag{"expiration", fmt.Sprint(now + 500)})
	store.SaveEvent(expired)
	store.SaveEvent(kept)

	if got := dial(t, url).query(nostr.Filter{Kinds: []nostr.Kind{1}}); !slices.Equal(got, []string{kept.ID.Hex()}) {
		t.Fatalf("got %v", got)
	}
	srv.purgeExpired()
	if srv.has(expired.ID) || !srv.has(kept.ID) {
		t.Fatal("wrong events purged")
	}
}

// Compares paginated reads to a plain scan, with many events in the same second.
func TestStoredPagination(t *testing.T) {
	t.Parallel()
	store := newStore(t)
	srv := New(Config{Store: store})
	srv.pageSize = 100
	rng := rand.New(rand.NewPCG(1, 2))
	keys := []nostr.SecretKey{nostr.Generate(), nostr.Generate(), nostr.Generate()}

	var all []nostr.Event
	for i := range 600 {
		at := nostr.Timestamp(1000 + rng.IntN(400))
		if i%2 == 0 {
			at = 1200
		}
		// Unsigned: the store does not check, and signing dominates the duration.
		evt := nostr.Event{Kind: nostr.Kind(1 + rng.IntN(3)), CreatedAt: at, PubKey: keys[rng.IntN(3)].Public(), Tags: nostr.Tags{
			{"t", fmt.Sprint(rng.IntN(3))}, {"t", fmt.Sprint(rng.IntN(3))}, {"k", fmt.Sprint(rng.IntN(3))}, {"l", fmt.Sprint(rng.IntN(3))}, {"n", fmt.Sprint(i)},
		}}
		evt.ID = evt.GetID()
		all = append(all, evt)
		if err := store.SaveEvent(evt); err != nil {
			t.Fatal(err)
		}
	}

	pk := func(i int) nostr.PubKey { return keys[i].Public() }
	for i, filter := range []nostr.Filter{
		{},
		{Kinds: []nostr.Kind{1}},
		{Kinds: []nostr.Kind{1, 2}, Since: 1100, Until: 1300},
		{Authors: []nostr.PubKey{pk(0), pk(1)}},
		{Authors: []nostr.PubKey{pk(0), pk(2)}, Kinds: []nostr.Kind{2, 3}},
		{Tags: nostr.TagMap{"t": {"0", "1"}}},
		{Tags: nostr.TagMap{"t": {"0"}, "k": {"1"}, "l": {"2"}}},
		{Kinds: []nostr.Kind{1}, Tags: nostr.TagMap{"t": {"0", "2"}, "k": {"1"}}},
		{IDs: []nostr.ID{all[0].ID, all[1].ID}, Kinds: []nostr.Kind{all[0].Kind}},
	} {
		want := map[nostr.ID]bool{}
		for _, evt := range all {
			if filter.Matches(evt) {
				want[evt.ID] = true
			}
		}

		last := nostr.Timestamp(1 << 40)
		got := map[nostr.ID]bool{}
		for evt := range srv.stored(filter) {
			if got[evt.ID] {
				t.Fatalf("filter %d: event sent twice", i)
			}
			if !want[evt.ID] {
				t.Fatalf("filter %d: unexpected event", i)
			}
			if filter.IDs == nil && evt.CreatedAt > last {
				t.Fatalf("filter %d: not sorted", i)
			}
			got[evt.ID], last = true, evt.CreatedAt
		}
		if len(got) != len(want) {
			t.Errorf("filter %d: got %d events, want %d", i, len(got), len(want))
		}

		filter.Limit = 150
		if got := len(slices.Collect(srv.stored(filter))); got != min(150, len(want)) {
			t.Errorf("filter %d: got %d events with a limit of 150, %d match", i, got, len(want))
		}
	}
}

func TestNegentropy(t *testing.T) {
	t.Parallel()
	store := newStore(t)
	_, url := start(t, Config{Store: store})
	sk := nostr.Generate()

	local := vector.New()
	missing := map[string]bool{}
	for i := range 300 {
		evt := nostr.Event{Kind: 1, PubKey: sk.Public(), CreatedAt: nostr.Timestamp(1000 + i)}
		evt.ID = evt.GetID()
		store.SaveEvent(evt)
		if i%10 == 0 {
			missing[evt.ID.Hex()] = true
		} else {
			local.Insert(evt.CreatedAt, evt.ID)
		}
	}
	local.Seal()

	c := dial(t, url)
	neg := negentropy.New(local, 60_000, true, true)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for id := range neg.HaveNots {
			delete(missing, id.Hex())
		}
	}()
	go func() {
		for range neg.Haves {
		}
	}()

	c.send("NEG-OPEN", "n", nostr.Filter{Kinds: []nostr.Kind{1}}, neg.Start())
	for {
		answer := c.expect("NEG-MSG", "n")
		next, err := neg.Reconcile(answer[2].(string))
		if err != nil {
			t.Fatal(err)
		}
		if next == "" {
			break
		}
		c.send("NEG-MSG", "n", next)
	}
	<-done
	if len(missing) != 0 {
		t.Fatalf("%d events not found", len(missing))
	}

	c.send("NEG-CLOSE", "n")
	c.send("NEG-MSG", "n", "61")
	c.expect("NEG-ERR", "n", "closed: unknown session")
}

func TestInformationDocument(t *testing.T) {
	t.Parallel()
	srv := New(Config{Info: nip11.RelayInformationDocument{Name: "test"}})
	r := httptest.NewRequest("GET", "/", nil)
	if srv.Handles(r) {
		t.Fatal("plain HTTP requests are not for the relay")
	}
	r.Header.Set("Accept", "application/nostr+json")
	if !srv.Handles(r) {
		t.Fatal("NIP-11 requests are for the relay")
	}
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, r)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"name":"test"`) || w.Header().Get("Access-Control-Allow-Origin") != "*" {
		t.Fatalf("got %d %s", w.Code, w.Body)
	}
}
