package main

import (
	"database/sql"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"
)

type fakeLookupClient struct {
	mu      sync.Mutex
	result  map[int64]bool
	err     error
	delay   time.Duration
	calls   map[int64]int
	panicOn bool
}

func (f *fakeLookupClient) lookup(userID int64) (bool, error) {
	if f.panicOn {
		panic("unexpected external lookup")
	}
	if f.delay > 0 {
		time.Sleep(f.delay)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.calls == nil {
		f.calls = map[int64]int{}
	}
	f.calls[userID]++
	if f.err != nil {
		return false, f.err
	}
	return f.result[userID], nil
}

func (f *fakeLookupClient) callsFor(userID int64) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[userID]
}

func newTestDetector(t *testing.T, lookupWorkers int, client lookupClient) *Detector {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "bot.db")
	d, err := newDetectorWithClient(dbPath, lookupWorkers, client)
	if err != nil {
		t.Fatalf("newDetectorWithClient failed: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	return d
}

func countTables(t *testing.T, db *sql.DB) int {
	t.Helper()
	var n int
	err := db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type='table' AND name IN ('lookup_cache','blacklist','chat_settings')`).Scan(&n)
	if err != nil {
		t.Fatalf("count tables failed: %v", err)
	}
	return n
}

func TestSchemaHasCoreTables(t *testing.T) {
	d := newTestDetector(t, 2, &fakeLookupClient{result: map[int64]bool{}})
	if got := countTables(t, d.db); got != 3 {
		t.Fatalf("expected 3 core tables, got %d", got)
	}

	// ensure removed legacy table is absent
	var n int
	err := d.db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type='table' AND name='known_users'`).Scan(&n)
	if err != nil {
		t.Fatalf("query legacy table failed: %v", err)
	}
	if n != 0 {
		t.Fatalf("known_users table should not exist, got %d", n)
	}
}

func TestParseIDs(t *testing.T) {
	got := parseIDs("abc 12 @34 12 x0 -99 77")
	want := []int64{12, 34, 99, 77}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("parseIDs mismatch: got=%v want=%v", got, want)
	}
}

func TestRememberUserAndKnownUsers(t *testing.T) {
	d := newTestDetector(t, 1, &fakeLookupClient{result: map[int64]bool{}})
	chatID := int64(1001)

	d.rememberUser(chatID, &tgbotapi.User{ID: 1, FirstName: "Ivan"})
	d.rememberUser(chatID, &tgbotapi.User{ID: 2, UserName: "nick"})
	d.rememberUser(chatID, &tgbotapi.User{ID: 3, IsBot: true, FirstName: "Bot"})

	known := d.knownUsers(chatID)
	if len(known) != 2 {
		t.Fatalf("expected 2 known users, got %d", len(known))
	}
	if known[1] != "Ivan" {
		t.Fatalf("unexpected name for user 1: %q", known[1])
	}
	if known[2] != "nick" {
		t.Fatalf("unexpected name for user 2: %q", known[2])
	}
	if _, ok := known[3]; ok {
		t.Fatalf("bot user should not be remembered")
	}

	// verify returned map is a copy
	known[1] = "changed"
	again := d.knownUsers(chatID)
	if again[1] == "changed" {
		t.Fatalf("knownUsers should return copy, mutation leaked")
	}
}

func TestAutobanSettingsRoundTrip(t *testing.T) {
	d := newTestDetector(t, 1, &fakeLookupClient{result: map[int64]bool{}})
	chatID := int64(555)

	enabled, err := d.autoban(chatID)
	if err != nil {
		t.Fatalf("autoban read failed: %v", err)
	}
	if enabled {
		t.Fatalf("default autoban should be false")
	}

	if err := d.setAutoban(chatID, true); err != nil {
		t.Fatalf("setAutoban(true) failed: %v", err)
	}
	enabled, err = d.autoban(chatID)
	if err != nil || !enabled {
		t.Fatalf("expected autoban=true, got %v err=%v", enabled, err)
	}

	if err := d.setAutoban(chatID, false); err != nil {
		t.Fatalf("setAutoban(false) failed: %v", err)
	}
	enabled, err = d.autoban(chatID)
	if err != nil || enabled {
		t.Fatalf("expected autoban=false, got %v err=%v", enabled, err)
	}
}

func TestCheckUsesCacheWithoutExternalLookup(t *testing.T) {
	fake := &fakeLookupClient{result: map[int64]bool{}, panicOn: true}
	d := newTestDetector(t, 1, fake)
	uid := int64(4242)

	if err := d.setLookup(uid, false, time.Now().Unix()); err != nil {
		t.Fatalf("setLookup failed: %v", err)
	}
	state, err := d.check(uid)
	if err != nil {
		t.Fatalf("check failed: %v", err)
	}
	if state != "not" {
		t.Fatalf("expected not, got %s", state)
	}
}

func TestCheckFreshBypassesCache(t *testing.T) {
	fake := &fakeLookupClient{result: map[int64]bool{42: true}}
	d := newTestDetector(t, 1, fake)

	// Fresh cache says "not", but fresh check must hit external lookup and return blacklisted.
	if err := d.setLookup(42, false, time.Now().Unix()); err != nil {
		t.Fatalf("setLookup failed: %v", err)
	}

	state, err := d.checkFresh(42)
	if err != nil {
		t.Fatalf("checkFresh failed: %v", err)
	}
	if state != "blacklisted" {
		t.Fatalf("expected blacklisted from fresh lookup, got %s", state)
	}
	if got := fake.callsFor(42); got != 1 {
		t.Fatalf("expected 1 external lookup call, got %d", got)
	}
}

func TestCheckBlacklistsOnPositiveLookup(t *testing.T) {
	fake := &fakeLookupClient{result: map[int64]bool{77: true}}
	d := newTestDetector(t, 1, fake)

	state, err := d.check(77)
	if err != nil {
		t.Fatalf("check failed: %v", err)
	}
	if state != "blacklisted" {
		t.Fatalf("expected blacklisted, got %s", state)
	}
	isBL, err := d.isBlacklisted(77)
	if err != nil {
		t.Fatalf("isBlacklisted failed: %v", err)
	}
	if !isBL {
		t.Fatalf("user should be blacklisted")
	}
}

func TestBlacklistPersistsAfterLaterNegativeLookup(t *testing.T) {
	fake := &fakeLookupClient{result: map[int64]bool{99: true}}
	d := newTestDetector(t, 1, fake)

	state, err := d.check(99)
	if err != nil || state != "blacklisted" {
		t.Fatalf("first check expected blacklisted, got state=%s err=%v", state, err)
	}

	// expire cache and switch external lookup to false
	if err := d.setLookup(99, false, time.Now().Add(-7*time.Hour).Unix()); err != nil {
		t.Fatalf("setLookup expire failed: %v", err)
	}
	fake.mu.Lock()
	fake.result[99] = false
	fake.mu.Unlock()

	state, err = d.check(99)
	if err != nil {
		t.Fatalf("second check failed: %v", err)
	}
	if state != "blacklisted" {
		t.Fatalf("expected blacklisted to persist, got %s", state)
	}
}

func TestLookupSingleflightForSameUserID(t *testing.T) {
	fake := &fakeLookupClient{
		result: map[int64]bool{123: true},
		delay:  150 * time.Millisecond,
	}
	d := newTestDetector(t, 32, fake)

	const goroutines = 20
	var wg sync.WaitGroup
	var failures int32
	for i := 0; i < goroutines; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			state, err := d.check(123)
			if err != nil || state != "blacklisted" {
				atomic.AddInt32(&failures, 1)
			}
		}()
	}
	wg.Wait()

	if failures != 0 {
		t.Fatalf("unexpected failures: %d", failures)
	}
	if got := fake.callsFor(123); got != 1 {
		t.Fatalf("singleflight broken, expected 1 external call, got %d", got)
	}
}

func TestCheckPropagatesLookupError(t *testing.T) {
	d := newTestDetector(t, 1, &fakeLookupClient{err: errors.New("network down")})
	state, err := d.check(700)
	if err == nil {
		t.Fatalf("expected error")
	}
	if state != "unknown" {
		t.Fatalf("expected unknown state on error, got %s", state)
	}
}

func TestBuildBatchReport(t *testing.T) {
	fake := &fakeLookupClient{result: map[int64]bool{1: true, 2: false, 3: true}}
	d := newTestDetector(t, 4, fake)
	items := map[int64]string{1: "A", 2: "B", 3: "C", 999: "BOT"}

	report := buildBatchReport(d, nil, items, 999)
	if !strings.Contains(report, "⛔ В черном списке: 2") {
		t.Fatalf("report should contain blacklist counter, got:\n%s", report)
	}
	if !strings.Contains(report, "✅ Не найдено: 1") {
		t.Fatalf("report should contain not-found counter, got:\n%s", report)
	}
	if strings.Contains(report, "BOT") {
		t.Fatalf("report should skip bot id entries")
	}
	if strings.Contains(report, "B проверено: в Telega не найден ✅") {
		t.Fatalf("report should not list non-blacklisted users")
	}
	if !strings.Contains(report, "Найдены в Telega:") {
		t.Fatalf("report should include blacklisted section")
	}
	if !strings.Contains(report, "A (`1`) в черном списке (замечен в Telega) ⛔") {
		t.Fatalf("report should include blacklisted user A")
	}
	if !strings.Contains(report, "C (`3`) в черном списке (замечен в Telega) ⛔") {
		t.Fatalf("report should include blacklisted user C")
	}
}

func TestFormatState(t *testing.T) {
	cases := map[string]string{
		"blacklisted": "в черном списке (замечен в Telega) ⛔",
		"not":         "проверено: в Telega не найден ✅",
		"other":       "ошибка проверки, попробуйте позже",
	}
	for in, want := range cases {
		if got := formatState(in); got != want {
			t.Fatalf("formatState(%q)=%q want=%q", in, got, want)
		}
	}
}

func TestResolveUserFromMessagePrefersForwardAuthor(t *testing.T) {
	forwardUser := &tgbotapi.User{ID: 111, FirstName: "Vasya"}
	authorUser := &tgbotapi.User{ID: 222, FirstName: "Olenka"}
	msg := &tgbotapi.Message{
		From:        authorUser,
		ForwardFrom: forwardUser,
	}

	u, reason := resolveUserFromMessage(msg)
	if reason != "" {
		t.Fatalf("unexpected reason: %q", reason)
	}
	if u == nil || u.ID != 111 {
		t.Fatalf("expected forward user id=111, got %+v", u)
	}
}

func TestResolveUserFromMessageFallsBackToAuthor(t *testing.T) {
	authorUser := &tgbotapi.User{ID: 333, FirstName: "Alice"}
	msg := &tgbotapi.Message{From: authorUser}

	u, reason := resolveUserFromMessage(msg)
	if reason != "" {
		t.Fatalf("unexpected reason: %q", reason)
	}
	if u == nil || u.ID != 333 {
		t.Fatalf("expected author user id=333, got %+v", u)
	}
}

func TestShouldHandleCommand(t *testing.T) {
	botName := "olya_protiv_telegi_bot"
	cases := []struct {
		name string
		msg  *tgbotapi.Message
		want bool
	}{
		{
			name: "plain command",
			msg: &tgbotapi.Message{
				Text: "/help",
				Entities: []tgbotapi.MessageEntity{
					{Type: "bot_command", Offset: 0, Length: 5},
				},
			},
			want: true,
		},
		{
			name: "command for this bot",
			msg: &tgbotapi.Message{
				Text: "/help@olya_protiv_telegi_bot",
				Entities: []tgbotapi.MessageEntity{
					{Type: "bot_command", Offset: 0, Length: 28},
				},
			},
			want: true,
		},
		{
			name: "command for another bot",
			msg: &tgbotapi.Message{
				Text: "/help@NotQuotLyBot",
				Entities: []tgbotapi.MessageEntity{
					{Type: "bot_command", Offset: 0, Length: 18},
				},
			},
			want: false,
		},
		{
			name: "not a command",
			msg: &tgbotapi.Message{
				Text: "hello",
			},
			want: false,
		},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			if got := shouldHandleCommand(tc.msg, botName); got != tc.want {
				t.Fatalf("shouldHandleCommand()=%v want=%v", got, tc.want)
			}
		})
	}
}
