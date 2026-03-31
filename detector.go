package main

import (
	"database/sql"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"
	_ "modernc.org/sqlite"
)

type Detector struct {
	mu        sync.Mutex
	db        *sql.DB
	client    lookupClient
	known     map[int64]map[int64]string
	lookupSem chan struct{}
	sfMu      sync.Mutex
	inflight  map[int64]*inflightLookup
}

type inflightLookup struct {
	done     chan struct{}
	isTelega bool
	err      error
}

func newDetector(dbPath string, lookupWorkers int) (*Detector, error) {
	return newDetectorWithClient(dbPath, lookupWorkers, newTelegaClient(defaultHTTPTimeout))
}

func newDetectorWithClient(dbPath string, lookupWorkers int, client lookupClient) (*Detector, error) {
	dir := filepath.Dir(dbPath)
	if dir != "." && dir != "" {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, err
		}
	}

	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		return nil, err
	}

	if _, err := db.Exec(`PRAGMA journal_mode=WAL;`); err != nil {
		_ = db.Close()
		return nil, err
	}
	if _, err := db.Exec(`PRAGMA synchronous=NORMAL;`); err != nil {
		_ = db.Close()
		return nil, err
	}
	if _, err := db.Exec(`PRAGMA busy_timeout=5000;`); err != nil {
		_ = db.Close()
		return nil, err
	}

	schema := `
CREATE TABLE IF NOT EXISTS lookup_cache (
  user_id INTEGER PRIMARY KEY,
  value INTEGER NOT NULL,
  checked_at INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS blacklist (
  user_id INTEGER PRIMARY KEY,
  seen_at INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS chat_settings (
  chat_id INTEGER PRIMARY KEY,
  autoban INTEGER NOT NULL DEFAULT 0,
  updated_at INTEGER NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_lookup_cache_checked_at ON lookup_cache(checked_at);
CREATE INDEX IF NOT EXISTS idx_blacklist_seen_at ON blacklist(seen_at);
CREATE INDEX IF NOT EXISTS idx_chat_settings_updated_at ON chat_settings(updated_at);
`
	if _, err := db.Exec(schema); err != nil {
		_ = db.Close()
		return nil, err
	}

	if lookupWorkers < 1 {
		lookupWorkers = 1
	}
	return &Detector{
		db:        db,
		client:    client,
		known:     map[int64]map[int64]string{},
		lookupSem: make(chan struct{}, lookupWorkers),
		inflight:  map[int64]*inflightLookup{},
	}, nil
}

func (d *Detector) Close() error {
	if d == nil || d.db == nil {
		return nil
	}
	return d.db.Close()
}

func boolToInt(v bool) int {
	if v {
		return 1
	}
	return 0
}

func (d *Detector) lookupConcurrency() int {
	if d == nil || d.lookupSem == nil || cap(d.lookupSem) < 1 {
		return 1
	}
	return cap(d.lookupSem)
}

func (d *Detector) rememberUser(chatID int64, user *tgbotapi.User) {
	if user == nil || user.ID == 0 || user.IsBot {
		return
	}

	name := strings.TrimSpace(user.FirstName + " " + user.LastName)
	if name == "" {
		name = user.UserName
	}
	if name == "" {
		name = fmt.Sprintf("user_%d", user.ID)
	}

	d.mu.Lock()
	defer d.mu.Unlock()
	if _, ok := d.known[chatID]; !ok {
		d.known[chatID] = map[int64]string{}
	}
	d.known[chatID][user.ID] = name
}

func (d *Detector) knownUsers(chatID int64) map[int64]string {
	d.mu.Lock()
	defer d.mu.Unlock()
	src := d.known[chatID]
	out := make(map[int64]string, len(src))
	for uid, name := range src {
		out[uid] = name
	}
	return out
}

func (d *Detector) autoban(chatID int64) (bool, error) {
	var flag int
	err := d.db.QueryRow(`SELECT autoban FROM chat_settings WHERE chat_id = ?`, chatID).Scan(&flag)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return flag == 1, nil
}

func (d *Detector) setAutoban(chatID int64, enabled bool) error {
	_, err := d.db.Exec(`
INSERT INTO chat_settings(chat_id, autoban, updated_at)
VALUES(?, ?, ?)
ON CONFLICT(chat_id) DO UPDATE SET
  autoban=excluded.autoban,
  updated_at=excluded.updated_at;
`, chatID, boolToInt(enabled), time.Now().Unix())
	return err
}

func (d *Detector) isBlacklisted(userID int64) (bool, error) {
	var one int
	err := d.db.QueryRow(`SELECT 1 FROM blacklist WHERE user_id = ? LIMIT 1`, userID).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

func (d *Detector) markBlacklisted(userID int64) error {
	now := time.Now().Unix()
	_, err := d.db.Exec(`
INSERT OR IGNORE INTO blacklist(user_id, seen_at)
VALUES(?, ?);
`, userID, now)
	return err
}

func (d *Detector) setLookup(userID int64, value bool, checkedAt int64) error {
	_, err := d.db.Exec(`
INSERT INTO lookup_cache(user_id, value, checked_at)
VALUES(?, ?, ?)
ON CONFLICT(user_id) DO UPDATE SET
  value=excluded.value,
  checked_at=excluded.checked_at;
`, userID, boolToInt(value), checkedAt)
	return err
}

func (d *Detector) getLookup(userID int64) (bool, int64, bool, error) {
	var valueInt int
	var checkedAt int64
	err := d.db.QueryRow(`SELECT value, checked_at FROM lookup_cache WHERE user_id = ?`, userID).Scan(&valueInt, &checkedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return false, 0, false, nil
	}
	if err != nil {
		return false, 0, false, err
	}
	return valueInt == 1, checkedAt, true, nil
}

func (d *Detector) limitedLookup(userID int64) (bool, error) {
	d.lookupSem <- struct{}{}
	defer func() { <-d.lookupSem }()
	return d.client.lookup(userID)
}

func (d *Detector) lookupSingleflight(userID int64) (bool, error) {
	d.sfMu.Lock()
	if call, ok := d.inflight[userID]; ok {
		d.sfMu.Unlock()
		<-call.done
		return call.isTelega, call.err
	}
	call := &inflightLookup{done: make(chan struct{})}
	d.inflight[userID] = call
	d.sfMu.Unlock()

	call.isTelega, call.err = d.limitedLookup(userID)

	d.sfMu.Lock()
	delete(d.inflight, userID)
	close(call.done)
	d.sfMu.Unlock()

	return call.isTelega, call.err
}

func (d *Detector) check(userID int64) (string, error) {
	if userID <= 0 {
		return "unknown", errors.New("invalid user id")
	}
	now := time.Now().Unix()

	cachedValue, checkedAt, ok, err := d.getLookup(userID)
	if err != nil {
		return "unknown", err
	}

	if ok && (now-checkedAt) <= int64(lookupTTL.Seconds()) {
		if cachedValue {
			if err := d.markBlacklisted(userID); err != nil {
				log.Printf("mark blacklist from cache failed: %v", err)
			}
			return "blacklisted", nil
		}
		blacklisted, err := d.isBlacklisted(userID)
		if err != nil {
			return "unknown", err
		}
		if blacklisted {
			return "blacklisted", nil
		}
		return "not", nil
	}

	isTelega, err := d.lookupSingleflight(userID)
	if err != nil {
		return "unknown", err
	}

	d.mu.Lock()
	defer d.mu.Unlock()

	if err := d.setLookup(userID, isTelega, now); err != nil {
		return "unknown", err
	}
	if isTelega {
		if err := d.markBlacklisted(userID); err != nil {
			return "unknown", err
		}
		return "blacklisted", nil
	}
	blacklisted, err := d.isBlacklisted(userID)
	if err != nil {
		return "unknown", err
	}
	if blacklisted {
		return "blacklisted", nil
	}
	return "not", nil
}

func (d *Detector) checkFresh(userID int64) (string, error) {
	if userID <= 0 {
		return "unknown", errors.New("invalid user id")
	}
	now := time.Now().Unix()

	isTelega, err := d.lookupSingleflight(userID)
	if err != nil {
		return "unknown", err
	}

	d.mu.Lock()
	defer d.mu.Unlock()

	if err := d.setLookup(userID, isTelega, now); err != nil {
		return "unknown", err
	}
	if isTelega {
		if err := d.markBlacklisted(userID); err != nil {
			return "unknown", err
		}
		return "blacklisted", nil
	}

	blacklisted, err := d.isBlacklisted(userID)
	if err != nil {
		return "unknown", err
	}
	if blacklisted {
		return "blacklisted", nil
	}
	return "not", nil
}
