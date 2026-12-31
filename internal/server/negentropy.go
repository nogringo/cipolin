package server

import (
	"context"
	"time"

	"fiatjaf.com/nostr"
	"fiatjaf.com/nostr/nip77/negentropy"
	"fiatjaf.com/nostr/nip77/negentropy/storage/vector"
)

const (
	negFrameSize   = 1024 * 1024
	negIdleTimeout = 2 * time.Minute
)

// negSession is one NIP-77 reconciliation. neg and idle are nil until the store has been read.
type negSession struct {
	cancel context.CancelFunc
	neg    *negentropy.Negentropy
	idle   *time.Timer
}

func (c *conn) openNegentropy(id string, filter nostr.Filter, message string) {
	ctx, cancel := context.WithCancel(c.ctx)
	session := &negSession{cancel: cancel}

	c.closeNegentropy(id)
	c.mu.Lock()
	c.negs[id] = session
	c.mu.Unlock()

	fail := func(reason string) { c.failNegentropy(id, session, reason) }

	c.run(func() {
		if rejected, reason := c.srv.reject(ctx, filter, "REQ"); rejected {
			fail(reason)
			return
		}

		events := vector.New()
		for evt := range c.srv.stored(filter) {
			if ctx.Err() != nil {
				return
			}
			if !isExpired(evt) {
				events.Insert(evt.CreatedAt, evt.ID)
			}
		}
		events.Seal()

		neg := negentropy.New(events, negFrameSize, false, false)
		answer, err := neg.Reconcile(message)
		if err != nil {
			fail("error: " + err.Error())
			return
		}

		c.mu.Lock()
		session.neg = neg
		session.idle = time.AfterFunc(negIdleTimeout, func() { fail("closed: no message for too long") })
		c.mu.Unlock()
		c.send("NEG-MSG", id, answer)
	}, fail)
}

func (c *conn) continueNegentropy(id, message string) {
	c.mu.Lock()
	session := c.negs[id]
	if session == nil || session.neg == nil {
		c.mu.Unlock()
		c.send("NEG-ERR", id, "closed: unknown session")
		return
	}
	session.idle.Reset(negIdleTimeout)
	c.mu.Unlock()

	answer, err := session.neg.Reconcile(message)
	if err != nil {
		c.failNegentropy(id, session, "error: "+err.Error())
		return
	}
	c.send("NEG-MSG", id, answer)
}

func (c *conn) closeNegentropy(id string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if session, ok := c.negs[id]; ok {
		c.dropNegentropyLocked(id, session)
	}
}

func (c *conn) failNegentropy(id string, session *negSession, reason string) {
	c.mu.Lock()
	current := c.negs[id] == session
	if current {
		c.dropNegentropyLocked(id, session)
	}
	c.mu.Unlock()
	if current {
		c.refuse(reason, "NEG-ERR", id)
	}
}

func (c *conn) dropNegentropyLocked(id string, session *negSession) {
	session.cancel()
	if session.idle != nil {
		session.idle.Stop()
	}
	delete(c.negs, id)
}
