package server

import (
	"errors"
	"fmt"
	"log"
	"slices"
	"strconv"
	"strings"
	"time"

	"fiatjaf.com/nostr"
	"fiatjaf.com/nostr/eventstore"
	"fiatjaf.com/nostr/nip70"
)

const (
	maxEventAge    = 24 * time.Hour
	maxEventFuture = 2 * time.Hour
)

// publish handles an EVENT message and returns the content of its OK answer.
func (c *conn) publish(evt nostr.Event) (ok bool, reason string) {
	s := c.srv

	if !evt.CheckID() {
		return false, "invalid: id is computed incorrectly"
	}
	if !evt.VerifySignature() {
		return false, "invalid: signature is invalid"
	}
	if evt.Kind == nostr.KindClientAuthentication {
		return false, "invalid: authentication events are not published"
	}

	age := time.Since(evt.CreatedAt.Time())
	if age > maxEventAge {
		return false, "invalid: event too old"
	}
	if age < -maxEventFuture {
		return false, "invalid: event too much in the future"
	}
	if isExpired(evt) {
		return false, "invalid: event has expired"
	}

	if nip70.IsProtected(evt) && !c.isAuthed(evt.PubKey) {
		return false, "auth-required: this event may only be published by its author"
	}
	if nip70.HasEmbeddedProtected(evt) {
		return false, "blocked: reposts must not embed protected events"
	}

	if evt.Kind.IsEphemeral() {
		if s.broadcast(evt) == 0 {
			return false, "mute: no one was listening for this"
		}
		return true, ""
	}

	const duplicate = "duplicate: already have this event"
	if s.has(evt.ID) {
		return true, duplicate
	}
	if s.isDeleted(evt) {
		return false, "blocked: a deletion request covers this event"
	}

	if evt.Kind.IsReplaceable() || evt.Kind.IsAddressable() {
		if err := s.cfg.Store.ReplaceEvent(evt); err != nil {
			return false, "error: " + err.Error()
		}
		// ReplaceEvent does not tell when it keeps a newer version.
		if !s.has(evt.ID) {
			return false, "blocked: a newer version of this event is stored"
		}
	} else if err := s.cfg.Store.SaveEvent(evt); errors.Is(err, eventstore.ErrDupEvent) {
		return true, duplicate
	} else if err != nil {
		return false, "error: " + err.Error()
	}

	if evt.Kind == nostr.KindDeletion {
		s.applyDeletion(evt)
	}

	s.broadcast(evt)
	return true, ""
}

func (s *Server) applyDeletion(request nostr.Event) {
	for _, tag := range request.Tags {
		if len(tag) < 2 {
			continue
		}

		var filter nostr.Filter
		switch tag[0] {
		case "e":
			id, err := nostr.IDFromHex(tag[1])
			if err != nil {
				continue
			}
			filter.IDs = []nostr.ID{id}
		case "a":
			parts := strings.SplitN(tag[1], ":", 3)
			if len(parts) != 3 || parts[1] != request.PubKey.Hex() {
				continue
			}
			number, err := strconv.ParseUint(parts[0], 10, 16)
			kind := nostr.Kind(number)
			if err != nil || !kind.IsReplaceable() && !kind.IsAddressable() {
				continue
			}
			filter.Kinds = []nostr.Kind{kind}
			filter.Authors = []nostr.PubKey{request.PubKey}
			filter.Until = request.CreatedAt
			if kind.IsAddressable() {
				filter.Tags = nostr.TagMap{"d": []string{parts[2]}}
			}
		default:
			continue
		}

		for _, target := range slices.Collect(s.stored(filter)) {
			if !mayDelete(request.PubKey, target) {
				continue
			}
			if err := s.cfg.Store.DeleteEvent(target.ID); err != nil {
				log.Printf("[server] Failed to delete event %s: %v", target.ID.Hex(), err)
			}
		}
	}
}

func mayDelete(signer nostr.PubKey, target nostr.Event) bool {
	if target.Kind == nostr.KindDeletion {
		return false
	}
	return slices.Contains(owners(target), signer)
}

// owners returns who may delete an event: its author, and the recipient of a gift wrap (NIP-59).
func owners(evt nostr.Event) []nostr.PubKey {
	pubkeys := []nostr.PubKey{evt.PubKey}
	if evt.Kind == nostr.KindGiftWrap {
		for tag := range evt.Tags.FindAll("p") {
			if pubkey, err := nostr.PubKeyFromHex(tag[1]); err == nil {
				pubkeys = append(pubkeys, pubkey)
			}
		}
	}
	return pubkeys
}

func (s *Server) isDeleted(evt nostr.Event) bool {
	if evt.Kind == nostr.KindDeletion {
		return false
	}

	requests := nostr.Filter{Kinds: []nostr.Kind{nostr.KindDeletion}, Authors: owners(evt)}
	requests.Tags = nostr.TagMap{"e": []string{evt.ID.Hex()}}
	if s.hasAny(requests) {
		return true
	}

	if !evt.Kind.IsReplaceable() && !evt.Kind.IsAddressable() {
		return false
	}
	identifier := ""
	if evt.Kind.IsAddressable() {
		identifier = evt.Tags.GetD()
	}
	requests.Tags = nostr.TagMap{"a": []string{fmt.Sprintf("%d:%s:%s", evt.Kind, evt.PubKey.Hex(), identifier)}}
	requests.Since = evt.CreatedAt
	return s.hasAny(requests)
}
