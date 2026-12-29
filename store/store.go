//go:build cgo

// Package store persists conversation contexts, named session mappings, and
// interactive prompt history in a single SQLite database (default:
// ~/.ag/sqlite3.db) via mattn/go-sqlite3 (requires CGo).
package store

import (
	"crypto/sha256"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "github.com/mattn/go-sqlite3"
	"github.com/speed2exe/ag/models"
)

const schemaSQL = `
CREATE TABLE IF NOT EXISTS contexts (
	id TEXT PRIMARY KEY,
	created_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_contexts_created_at ON contexts(created_at);

-- Each distinct message is stored once and shared by every context whose
-- history contains it. hash is the SHA-256 computed by messageHash.
CREATE TABLE IF NOT EXISTS messages (
	id INTEGER PRIMARY KEY,
	hash BLOB NOT NULL UNIQUE,
	kind TEXT NOT NULL,
	payload TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS context_items (
	context_id TEXT NOT NULL REFERENCES contexts(id) ON DELETE CASCADE,
	seq INTEGER NOT NULL,
	message_id INTEGER NOT NULL REFERENCES messages(id),
	PRIMARY KEY (context_id, seq)
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS idx_context_items_message_id ON context_items(message_id);

-- Written by older versions, which copied every message into each context.
-- Still read so that those contexts can be resumed until they expire.
CREATE TABLE IF NOT EXISTS context_messages (
	context_id TEXT NOT NULL REFERENCES contexts(id) ON DELETE CASCADE,
	seq INTEGER NOT NULL,
	kind TEXT NOT NULL,
	payload TEXT NOT NULL,
	PRIMARY KEY (context_id, seq)
);

CREATE TABLE IF NOT EXISTS context_summaries (
	context_id TEXT PRIMARY KEY REFERENCES contexts(id) ON DELETE CASCADE,
	summary TEXT NOT NULL,
	created_at INTEGER NOT NULL
);

CREATE TABLE IF NOT EXISTS sessions (
	key TEXT PRIMARY KEY,
	context_id TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS history (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	prompt TEXT NOT NULL,
	created_at INTEGER NOT NULL
);
`

// Store persists conversation contexts, session mappings, and interactive
// prompt history in a single SQLite database.
type Store struct {
	db *sql.DB
}

var (
	// ErrContextNotFound indicates the requested context ID does not exist.
	ErrContextNotFound = errors.New("context not found")

	errEmptyContextID = errors.New(`invalid context ID: ""`)
)

// Open opens (or creates) the SQLite database at dbPath, initializes the
// schema, and returns a ready Store.
func Open(dbPath string) (_ *Store, retErr error) {
	if dbPath == "" {
		return nil, errors.New("sqlite database path must not be empty")
	}

	const baseParams = "_busy_timeout=5000&_foreign_keys=on"
	dsn := "file::memory:?" + baseParams
	var absPath string
	if dbPath != ":memory:" {
		var err error
		absPath, err = filepath.Abs(dbPath)
		if err != nil {
			return nil, fmt.Errorf("failed to resolve database path %q: %w", dbPath, err)
		}
		if err := os.MkdirAll(filepath.Dir(absPath), 0o700); err != nil {
			return nil, fmt.Errorf("failed to create database directory: %w", err)
		}
		// Pre-create with 0600 before sql.Open so SQLite inherits restrictive
		// permissions when creating -wal and -shm sidecar files.
		f, err := os.OpenFile(absPath, os.O_CREATE|os.O_RDWR, 0o600)
		if err != nil {
			return nil, fmt.Errorf("failed to create sqlite database %q: %w", absPath, err)
		}
		if err := errors.Join(f.Chmod(0o600), f.Close()); err != nil {
			return nil, fmt.Errorf("failed to initialize sqlite database %q: %w", absPath, err)
		}
		dsn = (&url.URL{
			Scheme:   "file",
			Path:     filepath.ToSlash(absPath),
			RawQuery: baseParams + "&_journal_mode=WAL",
		}).String()
	}

	db, err := sql.Open("sqlite3", dsn)
	if err != nil {
		return nil, fmt.Errorf("failed to open sqlite database %q: %w", dbPath, err)
	}
	defer func() {
		if retErr != nil {
			_ = db.Close()
		}
	}()
	// SQLite allows one writer at a time; keeping a single pooled connection
	// prevents intra-process SQLITE_BUSY contention and keeps :memory: DBs alive.
	db.SetMaxOpenConns(1)

	if _, err := db.Exec(schemaSQL); err != nil {
		return nil, fmt.Errorf("failed to initialize sqlite schema: %w", err)
	}
	if absPath != "" {
		for _, path := range []string{absPath + "-wal", absPath + "-shm"} {
			if err := os.Chmod(path, 0o600); err != nil && !errors.Is(err, os.ErrNotExist) {
				return nil, fmt.Errorf("failed to set permissions on %q: %w", path, err)
			}
		}
	}
	return &Store{db: db}, nil
}

// Close closes the underlying SQLite database connection.
func (s *Store) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

func (s *Store) withTx(fn func(*sql.Tx) error) error {
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("failed to begin transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if err := fn(tx); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("failed to commit transaction: %w", err)
	}
	return nil
}

// SaveContext atomically persists messages under contextId inside a single
// SQLite transaction, storing only messages that no other context has. Any validation or encoding error rolls back cleanly.
func (s *Store) SaveContext(contextId string, messages []models.Message) error {
	if contextId == "" {
		return errEmptyContextID
	}

	return s.withTx(func(tx *sql.Tx) error {
		if _, err := tx.Exec(
			`INSERT INTO contexts (id, created_at) VALUES (?, ?)`,
			contextId, time.Now().UnixNano(),
		); err != nil {
			return fmt.Errorf("failed to insert context %q: %w", contextId, err)
		}

		if len(messages) == 0 {
			return nil
		}
		insertMessage, err := tx.Prepare(`INSERT INTO messages (hash, kind, payload) VALUES (?, ?, ?) ON CONFLICT(hash) DO NOTHING`)
		if err != nil {
			return fmt.Errorf("failed to prepare message insert for context %q: %w", contextId, err)
		}
		defer func() { _ = insertMessage.Close() }()
		insertItem, err := tx.Prepare(`INSERT INTO context_items (context_id, seq, message_id) SELECT ?, ?, id FROM messages WHERE hash = ?`)
		if err != nil {
			return fmt.Errorf("failed to prepare item insert for context %q: %w", contextId, err)
		}
		defer func() { _ = insertItem.Close() }()

		for i, msg := range messages {
			kind, err := messageKind(msg)
			if err != nil {
				return err
			}
			data, err := json.Marshal(msg, jsontext.AllowInvalidUTF8(true))
			if err != nil {
				return fmt.Errorf("failed to encode json: %w", err)
			}
			hash := messageHash(kind, data)
			if _, err := insertMessage.Exec(hash, kind, string(data)); err != nil {
				return fmt.Errorf("failed to insert message %d for context %q: %w", i, contextId, err)
			}
			if _, err := insertItem.Exec(contextId, i, hash); err != nil {
				return fmt.Errorf("failed to insert item %d for context %q: %w", i, contextId, err)
			}
		}
		return nil
	})
}

// LoadContext reads all messages stored for contextId in chronological order.
func (s *Store) LoadContext(contextId string) ([]models.Message, error) {
	if contextId == "" {
		return nil, errEmptyContextID
	}
	// The first branch yields a NULL row that tells an empty context from a
	// missing one.
	rows, err := s.db.Query(
		`SELECT NULL AS kind, NULL AS payload, -1 AS seq FROM contexts WHERE id = ?1
		 UNION ALL
		 SELECT m.kind, m.payload, i.seq
		 FROM context_items i JOIN messages m ON m.id = i.message_id
		 WHERE i.context_id = ?1
		 UNION ALL
		 SELECT kind, payload, seq FROM context_messages WHERE context_id = ?1
		 ORDER BY seq ASC`,
		contextId,
	)
	if err != nil {
		return nil, fmt.Errorf("failed to query messages for context %q: %w", contextId, err)
	}
	defer func() { _ = rows.Close() }()

	var messages []models.Message
	found := false
	for rows.Next() {
		found = true
		var kind sql.NullString
		var payload []byte
		var seq int
		if err := rows.Scan(&kind, &payload, &seq); err != nil {
			return nil, fmt.Errorf("failed to scan message for context %q: %w", contextId, err)
		}
		if !kind.Valid {
			continue
		}
		msg, err := newMessage(kind.String)
		if err != nil {
			return nil, err
		}
		if msg == nil {
			continue
		}
		if err := json.Unmarshal(payload, msg); err != nil {
			return nil, fmt.Errorf("failed to unmarshal %s message: %w", kind.String, err)
		}
		messages = append(messages, msg)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("failed iterating messages for context %q: %w", contextId, err)
	}
	if !found {
		return nil, fmt.Errorf("context %q: %w", contextId, ErrContextNotFound)
	}
	return messages, nil
}

func (s *Store) queryOptionalString(query string, args ...any) (string, error) {
	var val string
	if err := s.db.QueryRow(query, args...).Scan(&val); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", nil
		}
		return "", err
	}
	return val, nil
}

// LoadContextSummary returns the cached summary for contextId, or "" if none is cached.
func (s *Store) LoadContextSummary(contextId string) (string, error) {
	if contextId == "" {
		return "", errEmptyContextID
	}
	summary, err := s.queryOptionalString(`SELECT summary FROM context_summaries WHERE context_id = ?`, contextId)
	if err != nil {
		return "", fmt.Errorf("failed to query summary for context %q: %w", contextId, err)
	}
	return summary, nil
}

// SaveContextSummary caches a non-empty summary for contextId without
// overwriting an existing entry so subsequent readers converge on the first
// stored summary (a losing concurrent writer keeps its own text for its turn).
func (s *Store) SaveContextSummary(contextId, summary string) error {
	if contextId == "" {
		return errEmptyContextID
	}
	if strings.TrimSpace(summary) == "" {
		return errors.New("summary must not be empty")
	}
	if _, err := s.db.Exec(
		`INSERT INTO context_summaries (context_id, summary, created_at) VALUES (?, ?, ?) ON CONFLICT(context_id) DO NOTHING`,
		contextId, summary, time.Now().UnixNano(),
	); err != nil {
		return fmt.Errorf("failed to save summary for context %q: %w", contextId, err)
	}
	return nil
}

// RemoveOldContexts deletes contexts (plus their items and cached summaries via
// ON DELETE CASCADE) created earlier than now - ttl, and any messages that no
// context uses anymore. Returns the number of deleted contexts.
func (s *Store) RemoveOldContexts(ttl time.Duration) (int64, error) {
	if ttl <= 0 {
		return 0, nil
	}
	cutoff := time.Now().Add(-ttl).UnixNano()
	var removed int64
	err := s.withTx(func(tx *sql.Tx) error {
		if _, err := tx.Exec(
			`DELETE FROM sessions WHERE context_id IN (SELECT id FROM contexts WHERE created_at < ?)`,
			cutoff,
		); err != nil {
			return fmt.Errorf("failed to remove expired sessions: %w", err)
		}
		res, err := tx.Exec(`DELETE FROM contexts WHERE created_at < ?`, cutoff)
		if err != nil {
			return fmt.Errorf("failed to remove old contexts: %w", err)
		}
		var errAff error
		removed, errAff = res.RowsAffected()
		if errAff != nil {
			return fmt.Errorf("failed to check removed contexts count: %w", errAff)
		}
		// Run even if nothing was removed: older versions sharing the database
		// delete contexts without cleaning up messages.
		if _, err := tx.Exec(
			`DELETE FROM messages WHERE NOT EXISTS (SELECT 1 FROM context_items WHERE message_id = messages.id)`,
		); err != nil {
			return fmt.Errorf("failed to remove unused messages: %w", err)
		}
		return nil
	})
	return removed, err
}

// GetSession returns the stored context ID for key, or "" if no session exists.
func (s *Store) GetSession(key string) (string, error) {
	contextId, err := s.queryOptionalString(`SELECT context_id FROM sessions WHERE key = ?`, key)
	if err != nil {
		return "", fmt.Errorf("failed to query session %q: %w", key, err)
	}
	return contextId, nil
}

// SaveSession upserts the context ID mapped to key.
func (s *Store) SaveSession(key, contextId string) error {
	if key == "" {
		return errors.New("session key must not be empty")
	}
	if _, err := s.db.Exec(`INSERT OR REPLACE INTO sessions (key, context_id) VALUES (?, ?)`, key, contextId); err != nil {
		return fmt.Errorf("failed to save session %q: %w", key, err)
	}
	return nil
}

// LoadHistory returns persisted interactive prompts in chronological order
// (oldest first). If maxCount > 0, at most the most recent maxCount entries
// are returned; if maxCount == 0, nil is returned; if maxCount < 0, all
// entries are returned.
func (s *Store) LoadHistory(maxCount int) ([]string, error) {
	if maxCount == 0 {
		return nil, nil
	}
	rows, err := s.db.Query(
		`SELECT prompt FROM (SELECT id, prompt FROM history ORDER BY id DESC LIMIT ?) ORDER BY id ASC`,
		max(maxCount, -1),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to query prompt history: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var prompts []string
	for rows.Next() {
		var prompt string
		if err := rows.Scan(&prompt); err != nil {
			return nil, fmt.Errorf("failed to scan prompt history: %w", err)
		}
		prompts = append(prompts, prompt)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("failed iterating prompt history: %w", err)
	}
	return prompts, nil
}

// AddHistory appends prompt to the interactive history table and prunes older
// rows if maxCount >= 0 so at most maxCount entries remain.
func (s *Store) AddHistory(prompt string, maxCount int) error {
	if maxCount == 0 {
		if _, err := s.db.Exec(`DELETE FROM history`); err != nil {
			return fmt.Errorf("failed to prune history: %w", err)
		}
		return nil
	}
	return s.withTx(func(tx *sql.Tx) error {
		if _, err := tx.Exec(`INSERT INTO history (prompt, created_at) VALUES (?, ?)`, prompt, time.Now().UnixNano()); err != nil {
			return fmt.Errorf("failed to insert history prompt: %w", err)
		}
		if maxCount > 0 {
			if _, err := tx.Exec(
				`DELETE FROM history WHERE id NOT IN (SELECT id FROM history ORDER BY id DESC LIMIT ?)`,
				maxCount,
			); err != nil {
				return fmt.Errorf("failed to prune history: %w", err)
			}
		}
		return nil
	})
}

// messageHash identifies a message by its kind and encoded payload.
func messageHash(kind string, payload []byte) []byte {
	h := sha256.New()
	h.Write([]byte(kind))
	h.Write([]byte{0})
	h.Write(payload)
	return h.Sum(nil)
}

func messageKind(msg models.Message) (string, error) {
	var kind string
	var ok bool
	switch m := msg.(type) {
	case *models.Summary:
		kind, ok = "summary", m != nil
	case *models.UserPrompt:
		kind, ok = "user", m != nil
	case *models.AgentResponse:
		kind, ok = "agent_response", m != nil
	case *models.ToolCalls:
		kind, ok = "tools", m != nil
	case *models.OutputErr:
		kind, ok = "error", m != nil
	}
	if !ok {
		return "", fmt.Errorf("unsupported or nil message: %T", msg)
	}
	return kind, nil
}

func newMessage(kind string) (models.Message, error) {
	switch kind {
	case "summary":
		return new(models.Summary), nil
	case "user":
		return new(models.UserPrompt), nil
	case "agent_response":
		return new(models.AgentResponse), nil
	case "tools":
		return new(models.ToolCalls), nil
	case "error":
		return new(models.OutputErr), nil
	case "agent_reasoning":
		// Legacy row kind persisted by older versions; skip on load.
		return nil, nil
	default:
		return nil, fmt.Errorf("unsupported message kind: %q", kind)
	}
}
