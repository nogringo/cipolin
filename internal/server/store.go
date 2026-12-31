package server

import (
	"iter"
	"math"
	"slices"

	"fiatjaf.com/nostr"
)

const defaultPageSize = 1000

// stored returns the events of the store that match a filter, newest first.
//
// It reads page by page: the store allocates memory for the maximum number of events up front, and
// keeps a transaction open until the last one is consumed, which a slow client could make very long.
func (s *Server) stored(filter nostr.Filter) iter.Seq[nostr.Event] {
	return func(yield func(nostr.Event) bool) {
		if filter.LimitZero {
			return
		}
		remaining := filter.Limit
		if remaining <= 0 {
			remaining = math.MaxInt
		}

		page := filter
		page.Limit = 0
		size := s.pageSize
		seen := make(map[nostr.ID]struct{})

		for {
			events := slices.Collect(s.cfg.Store.QueryEvents(page, size))
			fresh := false
			for _, evt := range events {
				if _, ok := seen[evt.ID]; ok {
					continue
				}
				seen[evt.ID] = struct{}{}
				fresh = true

				// The store ignores the rest of a filter with ids, and does not check every tag.
				if !filter.Matches(evt) {
					continue
				}
				if !yield(evt) {
					return
				}
				if remaining--; remaining == 0 {
					return
				}
			}

			if filter.IDs != nil || len(events) < size {
				return
			}
			if !fresh {
				// More than a page of events share the same second.
				size *= 2
				continue
			}

			oldest := events[len(events)-1].CreatedAt
			if oldest <= 0 {
				return
			}
			if oldest != page.Until {
				clear(seen)
			}
			page.Until = oldest
			for _, evt := range events {
				if evt.CreatedAt == oldest {
					seen[evt.ID] = struct{}{}
				}
			}
		}
	}
}

func (s *Server) has(id nostr.ID) bool {
	return s.hasAny(nostr.Filter{IDs: []nostr.ID{id}})
}

func (s *Server) hasAny(filter nostr.Filter) bool {
	for range s.stored(filter) {
		return true
	}
	return false
}
