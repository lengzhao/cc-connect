package core

import (
	"context"
	"fmt"
	"slices"
	"strings"
)

type boundCreate struct {
	ctx                  context.Context
	key, alias, id, user string
	done                 chan struct{}
	session              *Session
	err                  error
}

// NewBoundSession publishes both mappings in one save. The first caller for
// a batch waits for the store lock. Other arrivals join it without a timer.
// No caller gets a session before its batch has been committed.
func (sm *SessionManager) NewBoundSession(ctx context.Context, key, alias, id, user string) (*Session, error) {
	if strings.TrimSpace(id) == "" || alias == "" || alias == key {
		return nil, fmt.Errorf("invalid session binding")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	r := &boundCreate{ctx: ctx, key: key, alias: alias, id: id, user: user, done: make(chan struct{})}
	sm.createMu.Lock()
	sm.creates = append(sm.creates, r)
	leader := len(sm.creates) == 1
	sm.createMu.Unlock()
	if leader {
		sm.commitCreates()
	}
	<-r.done
	return r.session, r.err
}

func (sm *SessionManager) commitCreates() {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	sm.createMu.Lock()
	batch := sm.creates
	sm.creates = nil
	sm.createMu.Unlock()

	// Only append new IDs. Record the previous channel state once per key so
	// failure to publish the file leaves no half-created sessions in memory.
	type prior struct {
		active string
		ids    []string
	}
	before := map[string]prior{}
	for _, r := range batch {
		if r.err = r.ctx.Err(); r.err != nil {
			continue
		}
		if sm.sessions[r.id] != nil || len(sm.userSessions[r.alias]) != 0 || sm.activeSession[r.alias] != "" {
			r.err = fmt.Errorf("session %q or binding already exists", r.id)
			continue
		}
		if _, ok := before[r.key]; !ok {
			before[r.key] = prior{sm.activeSession[r.key], sm.userSessions[r.key]}
		}
		r.session = sm.createLockedWithID(r.key, r.id, "default")
		r.session.CreatedBy = r.user
		sm.activeSession[r.alias] = r.id
		sm.userSessions[r.alias] = []string{r.id}
	}
	if len(before) > 0 {
		if err := sm.persistLocked(); err != nil {
			for _, r := range batch {
				if r.session == nil {
					continue
				}
				delete(sm.sessions, r.id)
				delete(sm.activeSession, r.alias)
				delete(sm.userSessions, r.alias)
				r.session, r.err = nil, err
			}
			for key, old := range before {
				sm.restoreBinding(key, old.active, old.ids)
			}
		}
	}
	for _, r := range batch {
		close(r.done)
	}
}

// ActivateBoundSession resumes only an exact member of key. A name match must
// never select another conversation. An unchanged mapping needs no disk write.
func (sm *SessionManager) ActivateBoundSession(key, alias, id string) (*Session, error) {
	sm.mu.Lock()
	defer sm.mu.Unlock()
	s := sm.sessions[id]
	if s == nil || !slices.Contains(sm.userSessions[key], id) {
		return nil, nil
	}
	oldKey, oldAlias, ids := sm.activeSession[key], sm.activeSession[alias], sm.userSessions[alias]
	bound := slices.Contains(ids, id)
	if oldKey == id && oldAlias == id && bound {
		return s, nil
	}
	sm.activeSession[key], sm.activeSession[alias] = id, id
	if !bound {
		sm.userSessions[alias] = append(ids, id)
	}
	if err := sm.persistLocked(); err != nil {
		sm.restoreBinding(key, oldKey, sm.userSessions[key])
		sm.restoreBinding(alias, oldAlias, ids)
		return nil, err
	}
	return s, nil
}

func (sm *SessionManager) restoreBinding(key, active string, ids []string) {
	if active == "" {
		delete(sm.activeSession, key)
	} else {
		sm.activeSession[key] = active
	}
	if ids == nil {
		delete(sm.userSessions, key)
	} else {
		sm.userSessions[key] = ids
	}
}
