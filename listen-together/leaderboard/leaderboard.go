// Package leaderboard keeps the all-time listening board: who has listened the
// longest, under the name they chose.
//
// The apps' presence heartbeat carries two optional fields — the nickname the
// user set and this install's all-time listening time in milliseconds. The
// store keeps, per install id, the latest name and the highest total ever
// reported (a total can only go up; an app restored from backup cannot pull
// the board backwards). Ids never leave the package: /api/stats/leaderboard
// publishes names and numbers only.
//
// The board survives a process restart through a small JSON file, flushed at
// most once every 30 s so a party-full of pings costs a handful of writes an
// hour. On a server that has a database the board lives there instead (the
// Sink below), because Render's disk is ephemeral across deploys and a board
// that forgets its listeners on every release is not a board.
package leaderboard

import (
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	maxNameRunes = 24
	maxMs        = int64(10*365*24*60*60) * 1000 // ten years; nothing real gets near it
)

type Entry struct {
	Name string `json:"name"`
	// Milliseconds listened, all time. The app formats it; the board ranks it.
	Ms int64 `json:"ms"`
	// The row's key - for a signed-in account, the vault-id hash that names
	// it everywhere. The app matches "you" by it first and by name only as a
	// fallback, because two listeners can share a display name but not an
	// identity. Empty for a row that never had an id (never the case in
	// practice; every row is filed under one).
	UID string `json:"uid,omitempty"`
}

type Snapshot struct {
	Leaders   []Entry `json:"leaders"`
	Listeners int     `json:"listeners"`
	UpdatedAt int64   `json:"updatedAt"`
}

type record struct {
	Name   string `json:"name,omitempty"`
	Ms     int64  `json:"ms"`
	LastMs int64  `json:"lastMs"`
	// Songs is the pre-2026-10 shape: a play count with no time. It is read
	// only so a saved board can drop those rows instead of publishing them as
	// a 0-minute listener.
	Songs *int `json:"songs,omitempty"`
	// Installs are the per-device install ids that have reported under this
	// account. They are kept so a later sign-out (or a ping from an older
	// build that sends no account key) still lands on the person's own row
	// instead of splitting the board in two again.
	Installs []string `json:"installs,omitempty"`
}

// demoName reports the rows that are not people and must never take a place on
// the leaderboard: the placeholder the old server seeded, and the name the
// sync probes signed themselves in with.
func demoName(name string) bool {
	trimmed := strings.TrimSpace(name)
	return strings.EqualFold(trimmed, "test listener") ||
		strings.EqualFold(trimmed, "syncprobe")
}

type Store struct {
	mu       sync.Mutex
	byID     map[string]*record
	path     string
	sink     Sink
	dirty    bool
	flushing bool
}

// Row is one listener's row in the shape a durable store keeps it: the id the
// board files it under, the name it shows, the listening time it has, and the
// installs that belong to it.
type Row struct {
	ID       string
	Name     string
	Ms       int64
	LastMs   int64
	Installs []string
}

// Sink is a durable place for the board. The server has a database; a laptop
// run does not, and falls back to the board's own file.
type Sink interface {
	SaveBoard(rows []Row) error
}

// SetSink hands the board a durable store. It is called once, at boot.
func (s *Store) SetSink(sink Sink) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sink = sink
}

// Rows returns every row the board holds, for a durable store to write.
func (s *Store) Rows() []Row {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.rowsLocked()
}

func (s *Store) rowsLocked() []Row {
	rows := make([]Row, 0, len(s.byID))
	for id, r := range s.byID {
		if r == nil {
			continue
		}
		rows = append(rows, Row{
			ID:       id,
			Name:     r.Name,
			Ms:       r.Ms,
			LastMs:   r.LastMs,
			Installs: append([]string(nil), r.Installs...),
		})
	}
	return rows
}

// ReplaceRows loads rows into the board, the way a restart from a durable
// store does. A row with no name still counts as a listener.
func (s *Store) ReplaceRows(rows []Row) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.byID = make(map[string]*record, len(rows))
	for _, row := range rows {
		if row.ID == "" || demoName(row.Name) {
			continue
		}
		s.byID[row.ID] = &record{
			Name:     row.Name,
			Ms:       row.Ms,
			LastMs:   row.LastMs,
			Installs: append([]string(nil), row.Installs...),
		}
	}
}

// RemoveAll drops the named rows from the board, the way a repair does, and
// reports how many were actually there. The next flush writes the removals
// through to the durable store.
func (s *Store) RemoveAll(ids []string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	removed := 0
	for _, id := range ids {
		if _, ok := s.byID[id]; ok {
			delete(s.byID, id)
			removed++
		}
	}
	if removed > 0 {
		s.dirty = true
	}
	return removed
}

// SetMinutesByID sets one row's total by its board id — the per-row version
// of SetMinutesMatching, for a row the admin corrects from the panel. The
// next flush writes it through to the durable store, and the board only ever
// raises a total afterwards, so a later ping from the same account keeps the
// row honest from its own side.
func (s *Store) SetMinutesByID(id string, ms int64) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	changed := 0
	if r := s.byID[id]; r != nil && r.Ms != ms {
		r.Ms = ms
		changed++
	}
	if changed > 0 {
		s.dirty = true
	}
	return changed
}

// SetMinutesMatching lowers every row whose name matches to ms, and reports
// how many rows it changed. A one-time repair uses it for a row whose score
// was forged; the board only ever raises a total afterwards, so a real ping
// from that person puts their true minutes back.
func (s *Store) SetMinutesMatching(match func(string) bool, ms int64) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	changed := 0
	for _, r := range s.byID {
		if r != nil && match(r.Name) && r.Ms != ms {
			r.Ms = ms
			changed++
		}
	}
	if changed > 0 {
		s.dirty = true
	}
	return changed
}

// MergeByName folds every row whose name is one of [names] into a single row:
// the one seen most recently, then the one with the most installs. The kept
// row carries the largest total (the same listening counted once, never the
// sum) and the union of the installs. The dropped rows' ids are added to the
// kept row's installs, so a later ping from a folded account resolves back to
// the kept row instead of opening a second one.
func (s *Store) MergeByName(names []string) (string, int) {
	want := make(map[string]bool, len(names))
	for _, n := range names {
		want[n] = true
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var ids []string
	for id, r := range s.byID {
		if r != nil && want[r.Name] {
			ids = append(ids, id)
		}
	}
	if len(ids) < 2 {
		return "", 0
	}
	sort.Slice(ids, func(i, j int) bool {
		a, b := s.byID[ids[i]], s.byID[ids[j]]
		if a.LastMs != b.LastMs {
			return a.LastMs > b.LastMs
		}
		if len(a.Installs) != len(b.Installs) {
			return len(a.Installs) > len(b.Installs)
		}
		return ids[i] < ids[j]
	})
	keep := ids[0]
	dst := s.byID[keep]
	removed := 0
	for _, id := range ids[1:] {
		src := s.byID[id]
		if src == nil {
			continue
		}
		if src.Ms > dst.Ms {
			dst.Ms = src.Ms
		}
		if src.LastMs > dst.LastMs {
			dst.LastMs = src.LastMs
		}
		for _, install := range src.Installs {
			dst.Installs = appendInstall(dst.Installs, install)
		}
		// The folded account's own key becomes an alias of the kept row.
		dst.Installs = appendInstall(dst.Installs, id)
		delete(s.byID, id)
		removed++
	}
	if removed > 0 {
		s.dirty = true
	}
	return dst.Name, removed
}

// NewStore loads the board from [path] (a missing file is a fresh board).
func NewStore(path string) *Store {
	s := &Store{byID: make(map[string]*record), path: path}
	if data, err := os.ReadFile(path); err == nil {
		var saved map[string]*record
		if json.Unmarshal(data, &saved) == nil && len(saved) > 0 {
			dropped := 0
			for id, r := range saved {
				// A legacy row has no millisecond total to rank, and the demo
				// row is not a person. Drop both; the next heartbeat from a
				// real install puts it back with a time.
				if r == nil || r.Songs != nil || demoName(r.Name) {
					delete(saved, id)
					dropped++
					continue
				}
			}
			s.byID = saved
			log.Printf("leaderboard: %d listeners loaded from %s (%d stale rows dropped)",
				len(saved), filepath.Base(path), dropped)
		}
	} else if !os.IsNotExist(err) {
		log.Printf("leaderboard: could not read %s: %v", path, err)
	}
	return s
}

// Record folds one heartbeat in. A blank name keeps the entry (its count still
// totals) but keeps it off the board until the user picks a name.
func (s *Store) Record(idHex, name string, ms int64, nowMs int64) {
	if ms < 0 {
		ms = 0
	}
	if ms > maxMs {
		ms = maxMs
	}
	name = sanitizeName(name)
	s.mu.Lock()
	defer s.mu.Unlock()
	// An install that has reported under an account before still belongs to
	// that account's row, even when this ping carries no account key.
	idHex = s.resolveLocked(idHex)
	if demoName(name) {
		// The old seed row may still be in memory from a pre-fix process.
		if _, ok := s.byID[idHex]; ok {
			delete(s.byID, idHex)
			s.dirty = true
		}
		return
	}
	r := s.byID[idHex]
	if r == nil {
		r = &record{}
		s.byID[idHex] = r
	}
	if name != "" || r.Name == "" {
		// An explicitly blank ping never erases a chosen name; a new one replaces it.
		if name != "" {
			r.Name = name
		}
	}
	if ms > r.Ms {
		r.Ms = ms
	}
	r.LastMs = nowMs
	s.dirty = true
}

// RecordAccount folds one heartbeat in under the account's own key, and folds
// the install's earlier row into it when there is one.
//
// The account key (the vault id) and the install id (a random per-device uuid)
// are two names for one person, and a client that had not signed in yet
// reported under the install id. When it signs in, its old row has to go: the
// board is a list of people, and one person with a phone and a PC is one row,
// not two rows that happen to share a face. The install row's minutes are
// folded in by the larger total, never by the sum — both rows report the same
// account's listening, so adding them would count an evening twice.
func (s *Store) RecordAccount(accountKey, installKey, name string, ms int64, nowMs int64) {
	s.mu.Lock()
	// A merged-away account is an alias of the row it was folded into, so its
	// next ping lands there instead of opening a second row.
	accountKey = s.resolveLocked(accountKey)
	// The install may have reported under another key before. That happens
	// every time someone plays signed out (the key is then the hash of their
	// Google login) and later signs in (the key is then the account id the
	// server issued). The board files a person under one row, so the old
	// row has to go in with the new one — otherwise the same listener shows
	// up twice under two names, which is what a board must never do.
	if installKey != "" && installKey != accountKey {
		owner := s.resolveLocked(installKey)
		if owner != "" && owner != accountKey && owner != installKey {
			s.foldIntoLocked(owner, accountKey)
		}
	}
	if installKey != "" && installKey != accountKey {
		old := s.byID[installKey]
		if old != nil {
			s.foldIntoLocked(installKey, accountKey)
		}
		row := s.byID[accountKey]
		if row == nil {
			row = &record{}
			s.byID[accountKey] = row
		}
		if len(row.Installs) == 0 || row.Installs[len(row.Installs)-1] != installKey {
			row.Installs = appendInstall(row.Installs, installKey)
		}
	}
	s.mu.Unlock()
	s.Record(accountKey, name, ms, nowMs)
}

// foldIntoLocked moves a row into another one and drops it: the same listener
// under two keys is one row. The larger total wins (both rows report the same
// account's listening, so adding them would count an evening twice), the
// target's name is kept when it has one, and the install lists are joined.
func (s *Store) foldIntoLocked(from, to string) {
	src := s.byID[from]
	if src == nil {
		return
	}
	dst := s.byID[to]
	if dst == nil {
		dst = &record{}
		s.byID[to] = dst
	}
	if dst.Name == "" {
		dst.Name = src.Name
	}
	if src.Ms > dst.Ms {
		dst.Ms = src.Ms
	}
	if src.LastMs > dst.LastMs {
		dst.LastMs = src.LastMs
	}
	for _, install := range src.Installs {
		dst.Installs = appendInstall(dst.Installs, install)
	}
	delete(s.byID, from)
	s.dirty = true
}

// resolveLocked answers the row a key belongs to: an install that has already
// reported under an account belongs to that account's row.
func (s *Store) resolveLocked(key string) string {
	if key == "" {
		return key
	}
	for id, r := range s.byID {
		if r == nil {
			continue
		}
		for _, install := range r.Installs {
			if install == key {
				return id
			}
		}
	}
	return key
}

// appendInstall adds an install id to a row's list, once.
func appendInstall(list []string, install string) []string {
	for _, existing := range list {
		if existing == install {
			return list
		}
	}
	return append(list, install)
}

// MinutesFor reports the total the board credits [key], or 0 when it has no
// row. The key is resolved like a ping, so an account that was folded into
// another answers with the row it landed on. Used by the presence reply so an
// app can show the same number the board does, instead of its own store's
// possibly-smaller one.
func (s *Store) MinutesFor(key string) int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	key = s.resolveLocked(key)
	if r := s.byID[key]; r != nil {
		return r.Ms
	}
	return 0
}

// Snapshot returns the top [n] named listeners, longest-listened first, plus
// how many installs the board counts. Ties read first-come: the sort is stable
// over id order, which the map gives no promises about, but the numbers are
// what matters on a board. An install that never set a name counts toward the
// total but is not a row; a named install with 0 minutes is a row, so a new
// account can see itself on the board before its first full song.
func (s *Store) Snapshot(n int, nowMs int64) Snapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	entries := make([]Entry, 0, len(s.byID))
	for id, r := range s.byID {
		if strings.TrimSpace(visibleName(r.Name)) != "" {
			entries = append(entries, Entry{Name: r.Name, Ms: r.Ms, UID: id})
		}
	}
	sort.SliceStable(entries, func(i, j int) bool { return entries[i].Ms > entries[j].Ms })
	if n > 0 && len(entries) > n {
		entries = entries[:n]
	}
	return Snapshot{Leaders: entries, Listeners: len(s.byID), UpdatedAt: nowMs}
}

// Reset clears the board - the admin panel's "reset everyone's minutes". The
// rows go from memory and the flush writes an empty board through, whose
// stale-row pass deletes them from the durable store. Clients learn of the
// reset separately, by the resetEpoch the admin controls carry: without it
// the next presence ping from every device would republish its stored total
// and the board would be right back where it started.
func (s *Store) Reset() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	removed := len(s.byID)
	if removed == 0 {
		return 0
	}
	s.byID = make(map[string]*record)
	s.dirty = true
	return removed
}

// RecordAccountExact is RecordAccount with one difference that changes what
// the board IS: the account's minutes are **replaced** with the reported
// total, not raised. The 1.9 clients publish exactly what their own screens
// show - the vault-merged, floor-raised all-time number - so the board row
// and the in-app headline are the same number by construction, and there is
// no server-side high-water drifting above what the listener actually has.
//
// It is only called for pings carrying a valid bearer session, where the
// server knows precisely which account is speaking; a ping with only a uid
// in the body keeps the raise-only rule, so an unauthenticated claim can
// never pull somebody's row down.
//
// Folding is identical to RecordAccount: the install row (an earlier
// signed-out identity of this same person) merges in by the larger total
// first, then the account's row is set to the ping's figure.
func (s *Store) RecordAccountExact(accountKey, installKey, name string, ms int64, nowMs int64) {
	s.mu.Lock()
	accountKey = s.resolveLocked(accountKey)
	if installKey != "" && installKey != accountKey {
		owner := s.resolveLocked(installKey)
		if owner != "" && owner != accountKey && owner != installKey {
			s.foldIntoLocked(owner, accountKey)
		}
	}
	if installKey != "" && installKey != accountKey {
		if old := s.byID[installKey]; old != nil {
			s.foldIntoLocked(installKey, accountKey)
		}
		row := s.byID[accountKey]
		if row == nil {
			row = &record{}
			s.byID[accountKey] = row
		}
		if len(row.Installs) == 0 || row.Installs[len(row.Installs)-1] != installKey {
			row.Installs = appendInstall(row.Installs, installKey)
		}
	}
	if ms < 0 {
		ms = 0
	}
	if ms > maxMs {
		ms = maxMs
	}
	name = sanitizeName(name)
	r := s.byID[accountKey]
	if r == nil {
		r = &record{}
		s.byID[accountKey] = r
	}
	if name != "" {
		r.Name = name
	}
	// The heart of exactness: the ping's figure IS the total.
	r.Ms = ms
	r.LastMs = nowMs
	s.dirty = true
	s.mu.Unlock()
}



// Flush writes the board out if it changed. Safe to call often; a no-op when clean.
//
// With a durable store the board goes there; without one it goes to the file
// beside the server, which is what a laptop run uses.
func (s *Store) Flush() {
	s.mu.Lock()
	if !s.dirty || s.flushing {
		s.mu.Unlock()
		return
	}
	s.dirty = false
	s.flushing = true
	if s.sink != nil {
		rows := s.rowsLocked()
		sink := s.sink
		s.mu.Unlock()
		err := sink.SaveBoard(rows)
		s.mu.Lock()
		s.flushing = false
		if err != nil {
			// A record may have landed while the write was out; try again next tick.
			log.Printf("leaderboard: save failed: %v", err)
			s.dirty = true
		}
		s.mu.Unlock()
		return
	}
	data, err := json.Marshal(s.byID)
	s.mu.Unlock()
	if err == nil {
		tmp := s.path + ".tmp"
		if err = os.WriteFile(tmp, data, 0o644); err == nil {
			err = os.Rename(tmp, s.path)
		}
	}
	s.mu.Lock()
	s.flushing = false
	if err != nil {
		// A record may have landed while the write was out; try again next tick.
		log.Printf("leaderboard: save failed: %v", err)
		s.dirty = true
	}
	s.mu.Unlock()
}

// StartFlushing saves changed boards every [interval] until the process ends.
func (s *Store) StartFlushing(interval time.Duration) {
	go func() {
		for range time.Tick(interval) {
			s.Flush()
		}
	}()
}

// sanitizeName keeps a name printable, short, and single-lined.
func sanitizeName(name string) string {
	name = strings.TrimSpace(visibleName(name))
	runes := []rune(name)
	if len(runes) > maxNameRunes {
		runes = runes[:maxNameRunes]
	}
	return strings.TrimSpace(string(runes))
}

// visibleName drops the characters that are not really characters: the
// control codes, and the zero-width and bidi marks a nickname can carry
// without anyone seeing them. A name that is only those marks is no name at
// all, and a board row that shows nothing is worse than no row.
func visibleName(name string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r < 0x20 || r == 0x7f:
			return -1
		case r == 0x200b || r == 0x200c || r == 0x200d || r == 0x200e || r == 0x200f:
			return -1
		case r == 0x202a || r == 0x202b || r == 0x202c || r == 0x202d || r == 0x202e:
			return -1
		case r == 0x2066 || r == 0x2067 || r == 0x2068 || r == 0x2069:
			return -1
		case r == 0xfeff:
			return -1
		}
		return r
	}, name)
}
