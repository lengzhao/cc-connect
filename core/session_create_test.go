package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestBoundSessionReload(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sessions.json")
	sm := NewSessionManager(path)
	const id = "id\"\n一"
	s, err := sm.NewBoundSession(t.Context(), "c", "alias", id, "original")
	if err != nil {
		t.Fatal(err)
	}
	sm = NewSessionManager(path)
	s = sm.GetActive("alias")
	if s == nil || s.ID != id || s.CreatedBy != "original" || sm.GetActive("c") != s {
		t.Fatal("incomplete initial snapshot")
	}
	s.AddHistory("user", "test\nmessage")
	s.SetContextResourceVersions(map[string]string{"a": "b"})
	sm.Save()
	if _, err = sm.NewBoundSession(t.Context(), "c", "b", "second", "other"); err != nil {
		t.Fatal(err)
	}
	if _, err = sm.NewBoundSession(t.Context(), "c", "other", id, "wrong"); err == nil {
		t.Fatal("duplicate id accepted")
	}
	if got, err := sm.ActivateBoundSession("wrong", "alias", id); err != nil || got != nil {
		t.Fatal("cross-channel resume")
	}
	if got, err := sm.ActivateBoundSession("c", "alias", id); err != nil || got != s {
		t.Fatalf("resume: %v", err)
	}
	before, _ := os.Stat(path)
	if _, err := sm.ActivateBoundSession("c", "alias", id); err != nil {
		t.Fatal(err)
	}
	after, _ := os.Stat(path)
	if !os.SameFile(before, after) {
		t.Fatal("unchanged resume rewrote the snapshot")
	}
	sm = NewSessionManager(path)
	if got := sm.GetActive("c"); got == nil || got != sm.GetActive("alias") || got.HistoryLen() != 1 || got.GetContextResourceVersions()["a"] != "b" {
		t.Fatal("lost session after restart")
	}
}

func TestBoundSessionFailureIsAtomic(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sessions.json")
	sm := NewSessionManager(path)
	old := sm.NewSession("c", "before")
	original, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	old.UpdatedAt = time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC) // cannot marshal
	if got, err := sm.NewBoundSession(t.Context(), "c", "alias", "new", "actor"); err == nil || got != nil {
		t.Fatal("saved invalid snapshot")
	}
	if sm.GetActive("c") != old || sm.GetActive("alias") != nil || len(sm.ListSessions("c")) != 1 || sm.FindByID("new") != nil {
		t.Fatal("partial in-memory binding")
	}
	data, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(original, data) {
		t.Fatal("replaced valid snapshot")
	}
}

func TestBoundSessionBatch(t *testing.T) {
	sm := NewSessionManager(filepath.Join(t.TempDir(), "sessions.json"))
	const n = 96
	var wg sync.WaitGroup
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	sm.mu.Lock() // simulate another disk flush
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			id := fmt.Sprintf("s-%d", i)
			c := t.Context()
			if i == 0 {
				c = ctx
			}
			s, err := sm.NewBoundSession(c, "channel", "alias-"+id, id, id)
			if i == 0 {
				if !errors.Is(err, context.Canceled) {
					t.Errorf("canceled: %v", err)
				}
				return
			}
			if err != nil || s == nil || s.ID != id {
				t.Errorf("create %s: %v", id, err)
			}
		}(i)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		sm.createMu.Lock()
		l := len(sm.creates)
		sm.createMu.Unlock()
		if l == n {
			break
		}
		if time.Now().After(deadline) {
			sm.mu.Unlock()
			wg.Wait()
			t.Fatal("did not queue all writers")
		}
		time.Sleep(time.Millisecond)
	}
	cancel()
	sm.mu.Unlock()
	wg.Wait()
	loaded := NewSessionManager(sm.storePath)
	if len(loaded.ListSessions("channel")) != n-1 || loaded.FindByID("s-0") != nil {
		t.Fatal("incorrect batch")
	}
	for _, s := range loaded.ListSessions("channel") {
		if s.CreatedBy != s.ID || loaded.GetActive("alias-"+s.ID) != s {
			t.Fatal("wrong owner or binding")
		}
	}
}

func TestSnapshotStreamingCompatibility(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sessions.json")
	sm := NewSessionManager(path)
	for i := 0; i < 200; i++ {
		s := sm.createLocked("channel", "name")
		s.AddHistory("user", strings.Repeat("x", 2048))
	}
	sm.Save()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var snap sessionSnapshot
	if err := json.Unmarshal(data, &snap); err != nil || len(snap.Sessions) != 200 || snap.Counter != 200 || !snap.PastIDTracking {
		t.Fatalf("snapshot: %v", err)
	}
	// Regression: the original pretty printer emitted an indented copy of the entire store.
	if bytes.Contains(data, []byte("\n  \"sessions\"")) {
		t.Fatal("still writes an indented store")
	}
}
