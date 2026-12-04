//go:build cgo

// Package store persists conversation contexts and interactive prompt history
// in a single SQLite database (default: ~/.ag/sqlite3.db) via mattn/go-sqlite3
// (requires CGo).
//
// Each context stores its messages in chronological sequence order. Contexts
// can chain to earlier contexts via a *models.ContextId message, which
// LoadContext expands recursively.
package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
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

CREATE TABLE IF NOT EXISTS context_messages (
	context_id TEXT NOT NULL REFERENCES contexts(id) ON DELETE CASCADE,
	seq INTEGER NOT NULL,
	kind TEXT NOT NULL,
	payload TEXT NOT NULL,
	PRIMARY KEY (context_id, seq)
);

CREATE TABLE IF NOT EXISTS history (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	prompt TEXT NOT NULL,
	created_at INTEGER NOT NULL
);
`

// Store persists conversation contexts and interactive prompt history in a
// single SQLite database.
type Store struct {
	db *sql.DB
}

var (
	// ErrContextNotFound indicates the requested context ID does not exist.
	ErrContextNotFound = errors.New("context not found")
	// ErrParentContextNotFound indicates an ancestor context referenced by a
	// context chain does not exist.
	ErrParentContextNotFound = errors.New("parent context not found")
)

const (
	maxContextDepth   = 256
	maxLoadedMessages = 100000
)

// Open opens (or creates) the SQLite database at dbPath, initializes the
// schema, and returns a ready Store.
func Open(dbPath string) (*Store, error) {
	dsn, absPath, err := buildDSN(dbPath)
	if err != nil {
		return nil, err
	}

	if absPath != "" {
		// Pre-create with 0600 before sql.Open so SQLite inherits restrictive
		// permissions when creating -wal and -shm sidecar files.
		f, err := os.OpenFile(absPath, os.O_CREATE|os.O_RDWR, 0o600)
		if err != nil {
			return nil, fmt.Errorf("failed to create sqlite database %q: %w", absPath, err)
		}
		if err := f.Close(); err != nil {
			return nil, fmt.Errorf("failed to close sqlite database %q: %w", absPath, err)
		}
		if err := os.Chmod(absPath, 0o600); err != nil {
			return nil, fmt.Errorf("failed to set permissions on %q: %w", absPath, err)
		}
	}

	db, err := sql.Open("sqlite3", dsn)
	if err != nil {
		return nil, fmt.Errorf("failed to open sqlite database %q: %w", dbPath, err)
	}
	// SQLite allows one writer at a time; keeping a single pooled connection
	// prevents intra-process SQLITE_BUSY contention and keeps :memory: DBs alive.
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)

	if _, err := db.Exec(schemaSQL); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("failed to initialize sqlite schema: %w", err)
	}
	if absPath != "" {
		for _, path := range []string{absPath + "-wal", absPath + "-shm"} {
			if err := os.Chmod(path, 0o600); err != nil && !errors.Is(err, os.ErrNotExist) {
				_ = db.Close()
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

func buildDSN(dbPath string) (string, string, error) {
	if dbPath == "" {
		return "", "", errors.New("sqlite database path must not be empty")
	}
	if dbPath == ":memory:" {
		return "file::memory:?_foreign_keys=on&_busy_timeout=5000&_txlock=immediate", "", nil
	}
	if strings.HasPrefix(dbPath, "file:") {
		u, err := url.Parse(dbPath)
		if err != nil {
			return "", "", fmt.Errorf("invalid sqlite DSN %q: %w", dbPath, err)
		}
		q := u.Query()
		if !q.Has("_foreign_keys") {
			q.Set("_foreign_keys", "on")
		}
		if !q.Has("_busy_timeout") {
			q.Set("_busy_timeout", "5000")
		}
		if !q.Has("_txlock") {
			q.Set("_txlock", "immediate")
		}
		u.RawQuery = q.Encode()
		return u.String(), "", nil
	}
	absPath, err := filepath.Abs(dbPath)
	if err != nil {
		return "", "", fmt.Errorf("failed to resolve database path %q: %w", dbPath, err)
	}
	if err := os.MkdirAll(filepath.Dir(absPath), 0o700); err != nil {
		return "", "", fmt.Errorf("failed to create database directory: %w", err)
	}
	u := &url.URL{
		Scheme:   "file",
		Path:     filepath.ToSlash(absPath),
		RawQuery: "_foreign_keys=on&_journal_mode=WAL&_busy_timeout=5000&_txlock=immediate",
	}
	return u.String(), absPath, nil
}

type encodedMessage struct {
	kind    string
	payload string
}

// SaveContext atomically persists messages under contextId inside a single
// SQLite transaction. Any validation or encoding error rolls back cleanly.
func (s *Store) SaveContext(contextId string, messages []models.Message) error {
	if contextId == "" {
		return fmt.Errorf("invalid context ID: %q", contextId)
	}

	encoded := make([]encodedMessage, len(messages))
	for i, msg := range messages {
		kind, err := messageKind(msg)
		if err != nil {
			return err
		}
		data, err := json.Marshal(msg, json.Deterministic(true), jsontext.AllowInvalidUTF8(true))
		if err != nil {
			return fmt.Errorf("failed to encode json: %w", err)
		}
		encoded[i] = encodedMessage{
			kind:    kind,
			payload: string(data),
		}
	}

	return s.withTx(func(tx *sql.Tx) error {
		if _, err := tx.Exec(
			`INSERT INTO contexts (id, created_at) VALUES (?, ?)`,
			contextId, time.Now().UnixNano(),
		); err != nil {
			return fmt.Errorf("failed to insert context %q: %w", contextId, err)
		}

		if len(encoded) == 0 {
			return nil
		}
		stmt, err := tx.Prepare(
			`INSERT INTO context_messages (context_id, seq, kind, payload) VALUES (?, ?, ?, ?)`,
		)
		if err != nil {
			return fmt.Errorf("failed to prepare message insert: %w", err)
		}
		defer func() { _ = stmt.Close() }()

		for i, m := range encoded {
			if _, err := stmt.Exec(contextId, i, m.kind, m.payload); err != nil {
				return fmt.Errorf("failed to insert message %d for context %q: %w", i, contextId, err)
			}
		}
		return nil
	})
}

// LoadContext reads all messages stored for contextId in chronological order,
// recursively expanding any parent *models.ContextId reference within a single
// read-only transaction snapshot.
func (s *Store) LoadContext(contextId string) ([]models.Message, error) {
	if contextId == "" {
		return nil, fmt.Errorf("invalid context ID: %q", contextId)
	}
	ctx := context.Background()
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to acquire sqlite connection: %w", err)
	}
	defer func() { _ = conn.Close() }()

	// Use explicit BEGIN DEFERRED instead of sql.DB.BeginTx so reads acquire a
	// shared snapshot rather than a write lock (go-sqlite3 applies _txlock=immediate
	// even when TxOptions.ReadOnly is true).
	if _, err := conn.ExecContext(ctx, `BEGIN DEFERRED`); err != nil {
		return nil, fmt.Errorf("failed to begin read transaction: %w", err)
	}
	defer func() {
		if _, rbErr := conn.ExecContext(ctx, `ROLLBACK`); rbErr != nil && !errors.Is(rbErr, sql.ErrConnDone) {
			// Force the single-connection pool to discard a connection stuck in
			// an open transaction instead of poisoning subsequent queries.
			_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		}
	}()
	return loadContextConn(ctx, conn, contextId, make(map[string]bool), make(map[string][]models.Message), 0)
}

// HasContext reports whether contextId exists in the store.
func (s *Store) HasContext(contextId string) (bool, error) {
	if contextId == "" {
		return false, nil
	}
	var exists int
	err := s.db.QueryRow(`SELECT 1 FROM contexts WHERE id = ?`, contextId).Scan(&exists)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

func loadContextConn(
	ctx context.Context,
	conn *sql.Conn,
	contextId string,
	visited map[string]bool,
	cache map[string][]models.Message,
	depth int,
) ([]models.Message, error) {
	if contextId == "" {
		return nil, fmt.Errorf("invalid context ID: %q", contextId)
	}
	if visited[contextId] {
		return nil, fmt.Errorf("cyclic context reference detected: %q", contextId)
	}
	if depth > maxContextDepth {
		return nil, fmt.Errorf("context reference depth exceeds limit (%d)", maxContextDepth)
	}
	if cached, ok := cache[contextId]; ok {
		return cached, nil
	}
	visited[contextId] = true
	defer delete(visited, contextId)

	var exists int
	if err := conn.QueryRowContext(ctx, `SELECT 1 FROM contexts WHERE id = ?`, contextId).Scan(&exists); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("context %q: %w (%w)", contextId, ErrContextNotFound, os.ErrNotExist)
		}
		return nil, fmt.Errorf("failed to query context %q: %w", contextId, err)
	}

	// Materialize all rows and close the cursor before recursing into parent
	// contexts so we never hold an open *sql.Rows across nested queries.
	rawRows, err := readContextMessageRowsConn(ctx, conn, contextId)
	if err != nil {
		return nil, err
	}

	messages := make([]models.Message, 0, len(rawRows))
	for _, row := range rawRows {
		msg, err := newMessageForKind(row.kind)
		if err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(row.payload), msg); err != nil {
			return nil, fmt.Errorf("failed to unmarshal %s message: %w", row.kind, err)
		}
		if ctxMsg, ok := msg.(*models.ContextId); ok {
			prevCtxMessages, err := loadContextConn(ctx, conn, ctxMsg.Id, visited, cache, depth+1)
			if err != nil {
				if errors.Is(err, ErrContextNotFound) {
					return nil, fmt.Errorf("failed to load previous context %q: %w (%w)", ctxMsg.Id, ErrParentContextNotFound, os.ErrNotExist)
				}
				return nil, fmt.Errorf("failed to load previous context: %w", err)
			}
			if len(messages)+len(prevCtxMessages) > maxLoadedMessages {
				return nil, fmt.Errorf("context %q exceeds maximum message limit (%d)", contextId, maxLoadedMessages)
			}
			messages = append(messages, prevCtxMessages...)
			continue
		}
		if len(messages) >= maxLoadedMessages {
			return nil, fmt.Errorf("context %q exceeds maximum message limit (%d)", contextId, maxLoadedMessages)
		}
		messages = append(messages, msg)
	}
	cache[contextId] = messages
	return messages, nil
}

func readContextMessageRowsConn(ctx context.Context, conn *sql.Conn, contextId string) ([]encodedMessage, error) {
	rows, err := conn.QueryContext(
		ctx,
		`SELECT kind, payload FROM context_messages WHERE context_id = ? ORDER BY seq ASC LIMIT ?`,
		contextId, maxLoadedMessages+1,
	)
	if err != nil {
		return nil, fmt.Errorf("failed to query messages for context %q: %w", contextId, err)
	}
	defer func() { _ = rows.Close() }()

	var result []encodedMessage
	for rows.Next() {
		var row encodedMessage
		if err := rows.Scan(&row.kind, &row.payload); err != nil {
			return nil, fmt.Errorf("failed to scan message for context %q: %w", contextId, err)
		}
		result = append(result, row)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("failed iterating messages for context %q: %w", contextId, err)
	}
	return result, nil
}

// RemoveOldContexts deletes contexts (and their messages via ON DELETE CASCADE)
// created earlier than now - ttl that are not referenced as ancestors by any
// retained context. Returns the number of deleted contexts.
func (s *Store) RemoveOldContexts(ttl time.Duration) (int64, error) {
	if ttl <= 0 {
		return 0, nil
	}
	cutoff := time.Now().Add(-ttl).UnixNano()
	var removed int64
	err := s.withTx(func(tx *sql.Tx) error {
		res, err := tx.Exec(`
			WITH RECURSIVE reachable(id) AS (
				SELECT id FROM contexts WHERE created_at >= ?
				UNION
				SELECT json_extract(cm.payload, '$.Id')
				FROM context_messages cm
				JOIN reachable r ON cm.context_id = r.id
				WHERE cm.kind = 'context' AND json_extract(cm.payload, '$.Id') IS NOT NULL
			)
			DELETE FROM contexts
			WHERE created_at < ? AND id NOT IN (SELECT id FROM reachable)
		`, cutoff, cutoff)
		if err != nil {
			return fmt.Errorf("failed to remove old contexts: %w", err)
		}
		removed, err = res.RowsAffected()
		if err != nil {
			return fmt.Errorf("failed to check removed contexts count: %w", err)
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return removed, nil
}

// LoadHistory returns persisted interactive prompts in chronological order
// (oldest first). If maxCount > 0, at most the most recent maxCount entries
// are returned; if maxCount == 0, nil is returned; if maxCount < 0, all
// entries are returned.
func (s *Store) LoadHistory(maxCount int) ([]string, error) {
	if maxCount == 0 {
		return nil, nil
	}
	limit := maxCount
	if limit < 0 {
		limit = -1
	}
	rows, err := s.db.Query(
		`SELECT prompt FROM (SELECT id, prompt FROM history ORDER BY id DESC LIMIT ?) ORDER BY id ASC`,
		limit,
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
	return s.withTx(func(tx *sql.Tx) error {
		if maxCount == 0 {
			if _, err := tx.Exec(`DELETE FROM history`); err != nil {
				return fmt.Errorf("failed to clear history: %w", err)
			}
			return nil
		}

		if _, err := tx.Exec(
			`INSERT INTO history (prompt, created_at) VALUES (?, ?)`,
			prompt, time.Now().UnixNano(),
		); err != nil {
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

func messageKind(msg models.Message) (string, error) {
	switch msg.(type) {
	case *models.Summary:
		return "summary", nil
	case *models.ContextId:
		return "context", nil
	case *models.UserPrompt:
		return "user", nil
	case *models.AgentReasoning:
		return "agent_reasoning", nil
	case *models.AgentResponse:
		return "agent_response", nil
	case *models.ToolCalls:
		return "tools", nil
	case *models.OutputErr:
		return "error", nil
	case *models.SystemReminder:
		return "system_reminder", nil
	default:
		return "", fmt.Errorf("unsupported message type: %T", msg)
	}
}

func newMessageForKind(kind string) (models.Message, error) {
	switch kind {
	case "summary":
		return &models.Summary{}, nil
	case "context":
		return &models.ContextId{}, nil
	case "user":
		return &models.UserPrompt{}, nil
	case "agent_reasoning":
		return &models.AgentReasoning{}, nil
	case "agent_response":
		return &models.AgentResponse{}, nil
	case "tools":
		return &models.ToolCalls{}, nil
	case "error":
		return &models.OutputErr{}, nil
	case "system_reminder":
		return &models.SystemReminder{}, nil
	default:
		return nil, fmt.Errorf("unsupported message kind: %q", kind)
	}
}
