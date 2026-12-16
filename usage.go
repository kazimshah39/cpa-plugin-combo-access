package main

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	_ "github.com/mattn/go-sqlite3"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

const maxTokens = 1<<53 - 1 // integers representable exactly by the dashboard

type tokenLimit struct {
	Tokens int64  `json:"tokens"`
	Period string `json:"period"`
}

func (l tokenLimit) valid() bool {
	switch l.Period {
	case "daily", "weekly", "monthly", "never":
		return l.Tokens > 0 && l.Tokens <= maxTokens
	}
	return false
}

// UTC calendar windows, not rolling durations. A zero start means all days.
func (l tokenLimit) window(now time.Time) (time.Time, time.Time) {
	day := now.UTC().Truncate(24 * time.Hour)
	switch l.Period {
	case "daily":
		return day, day.AddDate(0, 0, 1)
	case "weekly":
		start := day.AddDate(0, 0, -(int(day.Weekday())+6)%7)
		return start, start.AddDate(0, 0, 7)
	case "monthly":
		start := day.AddDate(0, 0, 1-day.Day())
		return start, start.AddDate(0, 1, 0)
	default:
		return time.Time{}, time.Time{}
	}
}

type tokenUsage struct {
	Used       int64      `json:"used"`
	Unreported int64      `json:"unreported"`
	ResetAt    *time.Time `json:"reset_at,omitempty"`
}

type tokenStore struct {
	mu sync.Mutex
	db *sql.DB
	// A failed delivery must not silently give the affected key free usage.
	// CPA can retry delivery of the same execution.
	failed   map[string]map[[32]byte]bool
	prunedAt time.Time
}

var errUsage = errors.New("token usage unavailable")

func (u *tokenStore) open(settingsPath string, create bool) error {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.db != nil {
		return nil
	}
	path := settingsPath + ".usage.sqlite"
	// Only the first opt-in may create the database. Never silently reset a
	// configured allowance if its accounting file disappeared on restart.
	if create {
		file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
		if err != nil {
			return errUsage
		}
		if file.Close() != nil {
			return errUsage
		}
	}
	filePath := filepath.ToSlash(path)
	if !strings.HasPrefix(filePath, "/") {
		filePath = "/" + filePath
	}
	dsn := url.URL{Scheme: "file", Path: filePath, RawQuery: "mode=rw&_busy_timeout=1500&_txlock=immediate&_journal_mode=WAL&_synchronous=FULL"}
	db, err := sql.Open("sqlite3", dsn.String())
	if err != nil {
		return errUsage
	}
	db.SetMaxOpenConns(1)
	if create {
		_, err = db.Exec(`
		CREATE TABLE IF NOT EXISTS daily(scope TEXT NOT NULL, day INTEGER NOT NULL,
			tokens INTEGER NOT NULL CHECK(typeof(tokens)='integer' AND tokens>=0),
			unreported INTEGER NOT NULL, PRIMARY KEY(scope,day)) WITHOUT ROWID;
		CREATE TABLE IF NOT EXISTS resets(scope TEXT PRIMARY KEY, at_ns INTEGER NOT NULL) WITHOUT ROWID;
		CREATE TABLE IF NOT EXISTS seen(id BLOB PRIMARY KEY, at_seconds INTEGER NOT NULL) WITHOUT ROWID;
		CREATE INDEX IF NOT EXISTS seen_time ON seen(at_seconds);`)
	}
	if err == nil {
		_, err = db.Exec(`SELECT tokens, unreported FROM daily LIMIT 0; SELECT at_ns FROM resets LIMIT 0; SELECT id FROM seen LIMIT 0;`)
	}
	if err != nil {
		db.Close()
		return errUsage
	}
	u.db = db
	u.failed = make(map[string]map[[32]byte]bool)
	return nil
}

func (u *tokenStore) close() {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.db != nil {
		u.db.Close()
		u.db = nil
	}
}

func (u *tokenStore) read(scope string, l tokenLimit, now time.Time) (tokenUsage, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	var v tokenUsage
	if u.db == nil || len(u.failed[scope]) != 0 {
		return v, errUsage
	}
	start, end := l.window(now)
	if !end.IsZero() {
		v.ResetAt = &end
	}
	err := u.db.QueryRow(`SELECT COALESCE(SUM(tokens),0),COALESCE(SUM(unreported),0)
		FROM daily WHERE scope=? AND day>=? AND day<=?`, scope, start.Unix(), now.Unix()).Scan(&v.Used, &v.Unreported)
	return v, err
}

// Read all current windows in one snapshot instead of issuing a request per
// option. Only return configured scopes; omit any with failed deliveries.
func (u *tokenStore) summary(limits map[string]tokenLimit, now time.Time) (map[string]tokenUsage, error) {
	values := make(map[string]tokenUsage, len(limits))
	if len(limits) == 0 {
		return values, nil
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.db == nil {
		return nil, errUsage
	}
	starts := make(map[string]int64, len(limits))
	earliest := now.Unix()
	for scope, limit := range limits {
		if len(u.failed[scope]) != 0 {
			continue
		}
		start, end := limit.window(now)
		starts[scope] = start.Unix()
		earliest = min(earliest, start.Unix())
		var value tokenUsage
		if !end.IsZero() {
			value.ResetAt = &end
		}
		values[scope] = value
	}
	rows, err := u.db.Query(`SELECT scope,day,tokens,unreported FROM daily WHERE day BETWEEN ? AND ?`, earliest, now.Unix())
	if err != nil {
		return nil, errUsage
	}
	defer rows.Close()
	for rows.Next() {
		var scope string
		var day, tokens, missing int64
		if err := rows.Scan(&scope, &day, &tokens, &missing); err != nil {
			return nil, errUsage
		}
		if value, ok := values[scope]; ok && day >= starts[scope] {
			value.Used += tokens
			value.Unreported += missing
			values[scope] = value
		}
	}
	return values, rows.Err()
}

func (u *tokenStore) reset(scope string, now time.Time) error {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.db == nil {
		return errUsage
	}
	tx, err := u.db.Begin()
	if err != nil {
		return errUsage
	}
	defer tx.Rollback()
	if _, err = tx.Exec(`INSERT OR REPLACE INTO resets(scope,at_ns) VALUES(?,?)`, scope, now.UnixNano()); err != nil {
		return errUsage
	}
	if _, err = tx.Exec(`DELETE FROM daily WHERE scope=?`, scope); err != nil {
		return errUsage
	}
	if err = tx.Commit(); err != nil {
		return errUsage
	}
	delete(u.failed, scope)
	return nil
}

// Fold each upstream execution into a per-day counter once. Different attempts
// on one client trace can consume real tokens; the trace is not a dedup key.
func (u *tokenStore) add(scope, requestID string, at time.Time, tokens int64) (err error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.db == nil {
		return errUsage
	}
	id := sha256.Sum256([]byte(scope + "\x00" + requestID))
	defer func() {
		if err != nil {
			if u.failed[scope] == nil {
				u.failed[scope] = make(map[[32]byte]bool)
			}
			u.failed[scope][id] = true
		} else {
			delete(u.failed[scope], id)
		}
	}()
	tx, err := u.db.Begin()
	if err != nil {
		return errUsage
	}
	defer tx.Rollback()
	// CPA's local replay queue is short-lived. Retain hashed IDs for a week;
	// reject replays older than that rather than adding them a second time.
	now := time.Now().UTC()
	cutoff := now.AddDate(0, 0, -7)
	if at.Before(cutoff) {
		return nil
	}
	prune := now.Sub(u.prunedAt) >= time.Hour
	if prune {
		if _, err = tx.Exec(`DELETE FROM seen WHERE at_seconds < ?`, cutoff.Unix()); err != nil {
			return errUsage
		}
	}
	res, err := tx.Exec(`INSERT OR IGNORE INTO seen(id,at_seconds) VALUES(?,?)`, id[:], at.Unix())
	if err != nil {
		return errUsage
	}
	added, err := res.RowsAffected()
	if err != nil {
		return errUsage
	}
	if added != 0 {
		_, err = tx.Exec(`INSERT INTO daily(scope,day,tokens,unreported)
			SELECT ?,?,?,? WHERE NOT EXISTS(SELECT 1 FROM resets WHERE scope=? AND at_ns>=?)
			ON CONFLICT(scope,day) DO UPDATE SET tokens=tokens+excluded.tokens,
			unreported=unreported+excluded.unreported`, scope, at.UTC().Truncate(24*time.Hour).Unix(), tokens, tokens == 0, scope, at.UnixNano())
		if err != nil {
			return errUsage
		}
	}
	if err = tx.Commit(); err != nil {
		return errUsage
	}
	if prune {
		u.prunedAt = now
	}
	return nil
}

func usageScope(key string) string {
	// Same derivation as CPA's authenticated caller_scope. This key is from
	// usage.handle, never a request body, query parameter or client header.
	hash := sha256.Sum256([]byte("cli-proxy-api:caller-scope:v1\x00" + strings.TrimSpace(key)))
	return hex.EncodeToString(hash[:])
}

func (a *application) recordUsage(raw []byte) error {
	s := a.state.Load()
	if s == nil || len(s.settings.Limits) == 0 {
		return nil
	}
	// Ignore unrelated fields such as failure bodies and upstream credentials.
	var r struct {
		RequestID, APIKey, Provider   string
		RequestedAt                   time.Time
		IsNativeKey, Generate, Failed bool
		Failure                       struct{ StatusCode int }
		TTFT                          time.Duration
		Detail                        struct{ TotalTokens int64 }
	}
	if json.Unmarshal(raw, &r) != nil {
		return errUsage
	}
	if !r.IsNativeKey || !r.Generate || r.Provider == pluginID || strings.TrimSpace(r.APIKey) == "" {
		return nil
	}
	scope := usageScope(r.APIKey)
	if _, ok := s.settings.Limits[scope]; !ok {
		return nil
	}
	// CPA normalizes provider-specific cache and reasoning fields into the
	// total. Do not add those subsets again or invent usage from prompt size.
	tokens := r.Detail.TotalTokens
	// A rejected request may have a measured time to first HTTP byte even
	// though generation never started. Do not flag ordinary 4xx rejections
	// as unmetered completions. Actual reported tokens always count.
	if tokens <= 0 && r.Failed && (r.TTFT <= 0 || (r.Failure.StatusCode >= 400 && r.Failure.StatusCode < 500)) {
		return nil
	}
	if r.RequestID == "" || r.RequestedAt.IsZero() {
		return errUsage
	}
	return a.usage.add(scope, r.RequestID, r.RequestedAt, max(0, tokens))
}

func (a *application) checkAllowance(scope string, limit tokenLimit) pluginapi.RequestInterceptResponse {
	now := time.Now().UTC()
	v, err := a.usage.read(scope, limit, now)
	if err == nil && v.Used < limit.Tokens {
		return pluginapi.RequestInterceptResponse{}
	}
	headers := http.Header{"Content-Type": {"application/json"}}
	status, kind, code, message := 503, "server_error", "token_usage_unavailable", "Token usage is unavailable. Ask the administrator to check usage storage."
	if err == nil {
		status, kind, code = 429, "rate_limit_error", "quota_exceeded"
		message = fmt.Sprintf("Token limit reached (%d of %d used).", v.Used, limit.Tokens)
		if v.ResetAt != nil {
			message += " Resets at " + v.ResetAt.Format(time.RFC3339) + "."
			headers.Set("Retry-After", strconv.Itoa(int(v.ResetAt.Sub(now).Seconds())+1))
		} else {
			message += " Ask the administrator to raise or reset the limit."
		}
	}
	body, _ := json.Marshal(map[string]any{"error": map[string]string{"type": kind, "code": code, "message": message}})
	return pluginapi.RequestInterceptResponse{Terminate: true, StatusCode: status, ResponseHeaders: headers, ResponseBody: body}
}
