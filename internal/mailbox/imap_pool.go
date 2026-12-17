package mailbox

import (
	"context"
	"crypto/sha256"
	"strings"
	"sync"
	"time"

	"github.com/emersion/go-imap"
	"github.com/emersion/go-imap/client"
)

const (
	maxIdleIMAP   = 128
	imapIdleTime  = 25 * time.Second
	imapProbeAge  = 4 * time.Second
	imapLeaseLife = 2 * time.Minute
)

type imapPurpose uint8

const (
	// STATUS must not reuse a connection with a selected inbox.
	metadataIMAP imapPurpose = iota
	messageIMAP
	transferIMAP
)

type imapKey struct {
	account mailboxIdentity
	login   [32]byte
	purpose imapPurpose
}

func sessionKey(a account, credential mailCredential, purpose imapPurpose) imapKey {
	login := []string{a.Email, a.Provider, credential.orderScope(a.ID), string(credential.method), credential.secret}
	return imapKey{a.identity(), sha256.Sum256([]byte(strings.Join(login, "\x00"))), purpose}
}

type imapSession struct {
	conn    *client.Client
	close   func()
	born    time.Time
	idle    time.Time
	expires *time.Timer
}

// A connection is removed while leased. Only successful operations may return it,
// and each message operation explicitly selects its own folder before reading.
type imapPool struct {
	mu       sync.Mutex
	idle     map[imapKey]*imapSession
	revision uint64
}

func (pool *imapPool) take(key imapKey) (*imapSession, uint64) {
	pool.mu.Lock()
	defer pool.mu.Unlock()
	session := pool.idle[key]
	if session != nil {
		delete(pool.idle, key)
		session.expires.Stop()
	}
	return session, pool.revision
}

func (pool *imapPool) put(key imapKey, session *imapSession, revision uint64) bool {
	pool.mu.Lock()
	defer pool.mu.Unlock()
	if pool.revision != revision || pool.idle[key] != nil || len(pool.idle) >= maxIdleIMAP {
		return false
	}
	if pool.idle == nil {
		pool.idle = make(map[imapKey]*imapSession)
	}
	pool.idle[key] = session
	session.idle = time.Now()
	// Compare the timer as well as the connection. A stopped callback may already
	// be waiting for the lock when the same connection returns from another lease.
	var timer *time.Timer
	timer = time.AfterFunc(imapIdleTime, func() {
		pool.mu.Lock()
		matches := pool.idle[key] == session && session.expires == timer
		if matches {
			delete(pool.idle, key)
		}
		pool.mu.Unlock()
		if matches {
			session.close()
		}
	})
	session.expires = timer
	return true
}

func (pool *imapPool) discard(id mailboxIdentity) {
	pool.mu.Lock()
	pool.revision++
	var stale []*imapSession
	for key, session := range pool.idle {
		if key.account == id {
			delete(pool.idle, key)
			session.expires.Stop()
			stale = append(stale, session)
		}
	}
	pool.mu.Unlock()
	for _, session := range stale {
		session.close()
	}
}

func (s *service) retireMailbox(a account) {
	s.tokens.invalidate(a.identity())
	s.sessions.discard(a.identity())
}

func (session *imapSession) reusable(key imapKey) bool {
	if time.Since(session.born)+operationTimeout >= imapLeaseLife {
		return false
	}
	select {
	case <-session.conn.LoggedOut():
		return false
	default:
		state := session.conn.State()
		return state == imap.AuthenticatedState || (key.purpose == messageIMAP && state == imap.SelectedState)
	}
}

type imapLease struct {
	conn    *client.Client
	release func(bool)
}

func (s *service) checkout(ctx context.Context, a account, credential mailCredential, purpose imapPurpose) (imapLease, error) {
	// Downloads have their own longer transfer deadline and do not compete for list connections.
	if purpose == transferIMAP {
		conn, closeConn, err := s.openIMAP(ctx, a, credential)
		return imapLease{conn, func(bool) { closeConn() }}, err
	}
	key := sessionKey(a, credential, purpose)
	session, revision := s.sessions.take(key)
	if session != nil {
		stop := context.AfterFunc(ctx, session.close)
		ok := session.reusable(key) && (time.Since(session.idle) < imapProbeAge || session.conn.Noop() == nil)
		if !stop() || !ok {
			session.close()
			session = nil
		}
	}
	if ctx.Err() != nil {
		if session != nil {
			session.close()
		}
		return imapLease{}, unavailable()
	}
	if session == nil {
		var err error
		session, err = s.newSession(ctx, a, credential)
		if err != nil {
			return imapLease{}, err
		}
	}
	stop := context.AfterFunc(ctx, session.close)
	return imapLease{session.conn, func(success bool) {
		if !stop() || ctx.Err() != nil || !success || !session.reusable(key) || !s.sessions.put(key, session, revision) {
			session.close()
		}
	}}, nil
}

func (s *service) newSession(ctx context.Context, a account, credential mailCredential) (*imapSession, error) {
	born := time.Now()
	life, cancel := context.WithTimeout(context.Background(), imapLeaseLife)
	stop := context.AfterFunc(ctx, cancel)
	conn, closeConn, err := s.openIMAP(life, a, credential)
	stopped := stop()
	if err != nil {
		cancel()
		return nil, err
	}
	if !stopped || ctx.Err() != nil {
		closeConn()
		cancel()
		return nil, unavailable()
	}
	closeSession := sync.OnceFunc(func() {
		cancel()
		closeConn()
	})
	return &imapSession{conn: conn, close: closeSession, born: born}, nil
}
