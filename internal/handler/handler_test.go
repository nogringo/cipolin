package handler

import (
	"io"
	"log"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"cipolin/internal/fetcher"
	"cipolin/internal/keys"
	"cipolin/internal/relay"

	"fiatjaf.com/nostr"
	"fiatjaf.com/nostr/eventstore/boltdb"
)

func newHandler(t *testing.T) *Handler {
	t.Helper()
	log.SetOutput(io.Discard)
	db := &boltdb.BoltBackend{Path: filepath.Join(t.TempDir(), "db")}
	if err := db.Init(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.Close)
	events := fetcher.NewEventFetcher(fetcher.NewCursorStore(db.DB), fetcher.Config{FetchTimeout: time.Second})
	return NewHandler(relay.NewSyncer(events, db, nil, nil, nil, nil), db, nil, nil, keys.NewMetricKeyManager(strings.Repeat("1", 64)), nil)
}

func TestStopsWhenConsumerStops(t *testing.T) {
	h := newHandler(t)
	id := strings.Repeat("ab", 32)
	filter := nostr.Filter{
		Kinds: []nostr.Kind{KindEventAssertion, KindAddressAssertion},
		Tags:  nostr.TagMap{"d": {id, id, id}},
	}
	received := 0
	for range h.HandleNIP85QueryQueryStored(t.Context(), filter) {
		received++
		break
	}
	if received != 1 {
		t.Fatalf("got %d events, want 1", received)
	}
}

func TestInvalidSubjects(t *testing.T) {
	h := newHandler(t)
	notHex := strings.Repeat("z", 64)
	for kind, subject := range map[nostr.Kind]string{KindUserAssertion: notHex, KindEventAssertion: notHex} {
		for range h.HandleNIP85QueryQueryStored(t.Context(), nostr.Filter{Kinds: []nostr.Kind{kind}, Tags: nostr.TagMap{"d": {subject}}}) {
			t.Fatalf("kind %d: got an assertion for an invalid subject", kind)
		}
	}
	// The author of an address is only read by the background sync, which must not panic.
	for range h.HandleNIP85QueryQueryStored(t.Context(), nostr.Filter{
		Kinds: []nostr.Kind{KindAddressAssertion}, Tags: nostr.TagMap{"d": {"30023:" + notHex + ":x"}},
	}) {
	}
}
