package server

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base32"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

// Store is the server's SQLite database: people, channels, messages and asks.
//
// One connection serves every query. A reference server's load fits in it, every write is serialised by it, and
// "the first answer wins" (section 10.2) is a conditional UPDATE that cannot race. A held call holds no
// connection: it waits on the hub (hold.go).
type Store struct {
	db *sql.DB
}

const schema = `
PRAGMA journal_mode = WAL;
PRAGMA foreign_keys = ON;
CREATE TABLE IF NOT EXISTS meta (k TEXT PRIMARY KEY, v BLOB NOT NULL);
CREATE TABLE IF NOT EXISTS people (
	id INTEGER PRIMARY KEY,
	name TEXT NOT NULL UNIQUE,
	key_hash BLOB NOT NULL UNIQUE,
	created_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS channels (
	id INTEGER PRIMARY KEY,
	name TEXT NOT NULL,
	token TEXT NOT NULL UNIQUE,
	created_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS messages (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	channel_id INTEGER NOT NULL REFERENCES channels(id) ON DELETE CASCADE,
	created_at INTEGER NOT NULL,
	title TEXT NOT NULL DEFAULT '',
	body TEXT NOT NULL,
	priority TEXT NOT NULL DEFAULT 'normal',
	url TEXT NOT NULL DEFAULT '',
	idem_key TEXT,
	delivered_at INTEGER
);
CREATE UNIQUE INDEX IF NOT EXISTS messages_idem ON messages(channel_id, idem_key) WHERE idem_key IS NOT NULL;
CREATE TABLE IF NOT EXISTS asks (
	message_id INTEGER PRIMARY KEY REFERENCES messages(id) ON DELETE CASCADE,
	choices TEXT NOT NULL,
	reply INTEGER NOT NULL,
	default_answer TEXT,
	sensitive INTEGER NOT NULL,
	expires_at INTEGER NOT NULL,
	status TEXT NOT NULL DEFAULT 'waiting',
	answer TEXT,
	answered_at INTEGER,
	answered_via TEXT,
	answered_by TEXT,
	callback_url TEXT NOT NULL DEFAULT '',
	callback_due_at INTEGER,
	callback_attempts INTEGER NOT NULL DEFAULT 0,
	callback_error TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS asks_waiting ON asks(expires_at) WHERE status = 'waiting';
CREATE INDEX IF NOT EXISTS asks_callbacks ON asks(callback_due_at) WHERE callback_due_at IS NOT NULL;
`

// Open opens (and makes, the first time) the database at path.
func Open(path string) (*Store, error) {
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(5000)&_txlock=immediate")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("the database %s could not be set up: %w", path, err)
	}
	return &Store{db: db}, nil
}

// Close closes the database.
func (s *Store) Close() error { return s.db.Close() }

func now() int64 { return time.Now().UnixMilli() }

func ms(t int64) time.Time { return time.UnixMilli(t).UTC() }

// Secret is the server's own key for answer capabilities and sign-in sessions, made on first use.
func (s *Store) Secret(ctx context.Context) ([]byte, error) {
	var v []byte
	err := s.db.QueryRowContext(ctx, `SELECT v FROM meta WHERE k = 'secret'`).Scan(&v)
	if err == nil {
		return v, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	v = make([]byte, 32)
	_, _ = rand.Read(v)
	if _, err := s.db.ExecContext(ctx, `INSERT INTO meta (k, v) VALUES ('secret', ?) ON CONFLICT DO NOTHING`, v); err != nil {
		return nil, err
	}
	err = s.db.QueryRowContext(ctx, `SELECT v FROM meta WHERE k = 'secret'`).Scan(&v)
	return v, err
}

var b32 = base32.StdEncoding.WithPadding(base32.NoPadding)

// NewToken is a channel token: 160 random bits, lowercase base32 (section 3).
func NewToken() string {
	var b [20]byte
	_, _ = rand.Read(b[:])
	return strings.ToLower(b32.EncodeToString(b[:]))
}

func keyHash(key string) []byte {
	h := sha256.Sum256([]byte(strings.TrimSpace(key)))
	return h[:]
}

// Person is someone who reads and answers.
type Person struct {
	ID   int64
	Name string
}

// AddPerson adds a person and returns their sign-in key, which is kept only as a hash.
func (s *Store) AddPerson(ctx context.Context, name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" || len([]rune(name)) > 64 {
		return "", errors.New("a person's name is 1 to 64 characters")
	}
	key := "ask_" + NewToken()
	_, err := s.db.ExecContext(ctx, `INSERT INTO people (name, key_hash, created_at) VALUES (?, ?, ?)`, name, keyHash(key), now())
	if err != nil && strings.Contains(err.Error(), "UNIQUE") {
		return "", fmt.Errorf("there is already a person named %q", name)
	}
	return key, err
}

// ResetPersonKey gives a person a new sign-in key; the old one stops working.
func (s *Store) ResetPersonKey(ctx context.Context, name string) (string, error) {
	key := "ask_" + NewToken()
	res, err := s.db.ExecContext(ctx, `UPDATE people SET key_hash = ? WHERE name = ?`, keyHash(key), strings.TrimSpace(name))
	if err != nil {
		return "", err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return "", fmt.Errorf("there is no person named %q", name)
	}
	return key, nil
}

// PersonByKey is the person a sign-in key belongs to.
func (s *Store) PersonByKey(ctx context.Context, key string) (Person, bool) {
	var p Person
	err := s.db.QueryRowContext(ctx, `SELECT id, name FROM people WHERE key_hash = ?`, keyHash(key)).Scan(&p.ID, &p.Name)
	return p, err == nil
}

// PersonByID is a person by id.
func (s *Store) PersonByID(ctx context.Context, id int64) (Person, bool) {
	p := Person{ID: id}
	err := s.db.QueryRowContext(ctx, `SELECT name FROM people WHERE id = ?`, id).Scan(&p.Name)
	return p, err == nil
}

// People lists everyone.
func (s *Store) People(ctx context.Context) ([]Person, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, name FROM people ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Person
	for rows.Next() {
		var p Person
		if err := rows.Scan(&p.ID, &p.Name); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// Channel is one channel.
type Channel struct {
	ID        int64
	Name      string
	Token     string
	CreatedAt int64
}

// AddChannel makes a channel.
func (s *Store) AddChannel(ctx context.Context, name string) (Channel, error) {
	name = strings.TrimSpace(name)
	if name == "" || len([]rune(name)) > 64 {
		return Channel{}, errors.New("a channel's name is 1 to 64 characters")
	}
	c := Channel{Name: name, Token: NewToken(), CreatedAt: now()}
	res, err := s.db.ExecContext(ctx, `INSERT INTO channels (name, token, created_at) VALUES (?, ?, ?)`, c.Name, c.Token, c.CreatedAt)
	if err != nil {
		return Channel{}, err
	}
	c.ID, err = res.LastInsertId()
	return c, err
}

// NewChannelToken replaces a channel's token (section 3): the old address stops working.
func (s *Store) NewChannelToken(ctx context.Context, id int64) (Channel, error) {
	tok := NewToken()
	if _, err := s.db.ExecContext(ctx, `UPDATE channels SET token = ? WHERE id = ?`, tok, id); err != nil {
		return Channel{}, err
	}
	return s.ChannelByID(ctx, id)
}

// DeleteChannel deletes a channel and its messages.
func (s *Store) DeleteChannel(ctx context.Context, id int64) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM channels WHERE id = ?`, id)
	return err
}

// ChannelByToken is the channel at a token.
func (s *Store) ChannelByToken(ctx context.Context, token string) (Channel, bool, error) {
	var c Channel
	err := s.db.QueryRowContext(ctx, `SELECT id, name, token, created_at FROM channels WHERE token = ?`, token).
		Scan(&c.ID, &c.Name, &c.Token, &c.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return c, false, nil
	}
	return c, err == nil, err
}

// ChannelByID is a channel by id.
func (s *Store) ChannelByID(ctx context.Context, id int64) (Channel, error) {
	var c Channel
	err := s.db.QueryRowContext(ctx, `SELECT id, name, token, created_at FROM channels WHERE id = ?`, id).
		Scan(&c.ID, &c.Name, &c.Token, &c.CreatedAt)
	return c, err
}

// Channels lists every channel.
func (s *Store) Channels(ctx context.Context) ([]Channel, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, name, token, created_at FROM channels ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Channel
	for rows.Next() {
		var c Channel
		if err := rows.Scan(&c.ID, &c.Name, &c.Token, &c.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// Message is one message, with its ask when it asks something.
type Message struct {
	ID          int64
	ChannelID   int64
	ChannelName string
	CreatedAt   int64
	Title       string
	Body        string
	Priority    string
	URL         string
	DeliveredAt *int64
	Ask         *AskRow
}

// AskRow is an ask as it is kept.
type AskRow struct {
	MessageID   int64
	ChannelID   int64
	Choices     []string
	Reply       bool
	Default     *string
	Sensitive   bool
	ExpiresAt   int64
	Status      string
	Answer      *string
	AnsweredAt  *int64
	AnsweredVia *string
	AnsweredBy  *string
	CallbackURL string
}

// NewMessage is a message to keep.
type NewMessage struct {
	ChannelID   int64
	Title       string
	Body        string
	Priority    string
	URL         string
	IdemKey     string
	Choices     []string
	Reply       bool
	Default     string
	Sensitive   bool
	Expires     time.Duration
	CallbackURL string
	IsAsk       bool
}

// idemKeep is how long a channel keeps an Idempotency-Key (section 14).
const idemKeep = 24 * time.Hour

// Insert keeps a message, or finds the one an earlier send with the same Idempotency-Key kept. duplicate is true
// for the latter.
func (s *Store) Insert(ctx context.Context, m NewMessage) (id int64, duplicate bool, err error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, false, err
	}
	defer tx.Rollback()
	t := now()
	var idem any
	if m.IdemKey != "" {
		idem = m.IdemKey
		err := tx.QueryRowContext(ctx, `SELECT id FROM messages WHERE channel_id = ? AND idem_key = ? AND created_at > ?`,
			m.ChannelID, m.IdemKey, t-idemKeep.Milliseconds()).Scan(&id)
		if err == nil {
			return id, true, tx.Commit()
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return 0, false, err
		}
		// A key older than a day is free again.
		if _, err := tx.ExecContext(ctx, `UPDATE messages SET idem_key = NULL WHERE channel_id = ? AND idem_key = ?`,
			m.ChannelID, m.IdemKey); err != nil {
			return 0, false, err
		}
	}
	res, err := tx.ExecContext(ctx, `INSERT INTO messages (channel_id, created_at, title, body, priority, url, idem_key)
		VALUES (?, ?, ?, ?, ?, ?, ?)`, m.ChannelID, t, m.Title, m.Body, m.Priority, m.URL, idem)
	if err != nil {
		return 0, false, err
	}
	if id, err = res.LastInsertId(); err != nil {
		return 0, false, err
	}
	if m.IsAsk {
		choices, _ := json.Marshal(m.Choices)
		var def any
		if m.Default != "" {
			def = m.Default
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO asks (message_id, choices, reply, default_answer, sensitive, expires_at, callback_url)
			VALUES (?, ?, ?, ?, ?, ?, ?)`, id, string(choices), m.Reply, def, m.Sensitive, t+m.Expires.Milliseconds(), m.CallbackURL); err != nil {
			return 0, false, err
		}
	}
	return id, false, tx.Commit()
}

const messageCols = `m.id, m.channel_id, c.name, m.created_at, m.title, m.body, m.priority, m.url, m.delivered_at,
	a.message_id, a.choices, a.reply, a.default_answer, a.sensitive, a.expires_at, a.status, a.answer, a.answered_at,
	a.answered_via, a.answered_by, a.callback_url`

const messageFrom = ` FROM messages m JOIN channels c ON c.id = m.channel_id LEFT JOIN asks a ON a.message_id = m.id `

type scanner interface{ Scan(...any) error }

func scanMessage(r scanner) (Message, error) {
	var m Message
	var askID sql.NullInt64
	var choices, status, callback sql.NullString
	var reply, sensitive sql.NullBool
	var expires sql.NullInt64
	var a AskRow
	err := r.Scan(&m.ID, &m.ChannelID, &m.ChannelName, &m.CreatedAt, &m.Title, &m.Body, &m.Priority, &m.URL, &m.DeliveredAt,
		&askID, &choices, &reply, &a.Default, &sensitive, &expires, &status, &a.Answer, &a.AnsweredAt, &a.AnsweredVia,
		&a.AnsweredBy, &callback)
	if err != nil {
		return m, err
	}
	if askID.Valid {
		a.MessageID, a.ChannelID = m.ID, m.ChannelID
		_ = json.Unmarshal([]byte(choices.String), &a.Choices)
		if a.Choices == nil {
			a.Choices = []string{}
		}
		a.Reply, a.Sensitive, a.ExpiresAt, a.Status, a.CallbackURL = reply.Bool, sensitive.Bool, expires.Int64, status.String, callback.String
		m.Ask = &a
	}
	return m, nil
}

// Message reads one message. ok is false when there is none.
func (s *Store) Message(ctx context.Context, id int64) (Message, bool, error) {
	m, err := scanMessage(s.db.QueryRowContext(ctx, `SELECT `+messageCols+messageFrom+`WHERE m.id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return m, false, nil
	}
	return m, err == nil, err
}

// Messages lists messages newest first: before is an id to list below (0 for the newest), after one to list above.
func (s *Store) Messages(ctx context.Context, channelID int64, before, after int64, limit int) ([]Message, error) {
	q := `SELECT ` + messageCols + messageFrom + `WHERE (? = 0 OR m.channel_id = ?) AND (? = 0 OR m.id < ?) AND m.id > ?
		ORDER BY m.id DESC LIMIT ?`
	if after > 0 {
		q = `SELECT ` + messageCols + messageFrom + `WHERE (? = 0 OR m.channel_id = ?) AND (? = 0 OR m.id < ?) AND m.id > ?
		ORDER BY m.id ASC LIMIT ?`
	}
	rows, err := s.db.QueryContext(ctx, q, channelID, channelID, before, before, after, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Message
	for rows.Next() {
		m, err := scanMessage(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// MarkDelivered records that a message reached one of the person's devices.
func (s *Store) MarkDelivered(ctx context.Context, ids ...int64) error {
	t := now()
	for _, id := range ids {
		if _, err := s.db.ExecContext(ctx, `UPDATE messages SET delivered_at = ? WHERE id = ? AND delivered_at IS NULL`, t, id); err != nil {
			return err
		}
	}
	return nil
}

// Answer records an answer when the ask is waiting and before its time: the first answer wins. ok is false when
// the ask was not waiting (the caller reads what it is now).
func (s *Store) Answer(ctx context.Context, id int64, answer, via string, by *string) (bool, error) {
	t := now()
	res, err := s.db.ExecContext(ctx, `UPDATE asks SET status = 'answered', answer = ?, answered_at = ?, answered_via = ?,
		answered_by = ?, callback_due_at = CASE WHEN callback_url <> '' THEN ? END
		WHERE message_id = ? AND status = 'waiting' AND expires_at > ?`, answer, t, via, by, t, id, t)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

// Expire closes one waiting ask as its time running out does (section 11): with its default as the answer when
// it has one. A send whose Wait ran out uses it (section 7.2).
func (s *Store) Expire(ctx context.Context, id int64) (bool, error) {
	t := now()
	res, err := s.db.ExecContext(ctx, `UPDATE asks SET status = 'expired', answer = default_answer, answered_at = ?,
		answered_via = CASE WHEN default_answer IS NULL THEN NULL ELSE 'default' END,
		callback_due_at = CASE WHEN callback_url <> '' THEN ? END
		WHERE message_id = ? AND status = 'waiting'`, t, t, id)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

// ExpireDue closes every waiting ask past its time and returns their ids.
func (s *Store) ExpireDue(ctx context.Context) ([]int64, error) {
	t := now()
	rows, err := s.db.QueryContext(ctx, `UPDATE asks SET status = 'expired', answer = default_answer, answered_at = ?,
		answered_via = CASE WHEN default_answer IS NULL THEN NULL ELSE 'default' END,
		callback_due_at = CASE WHEN callback_url <> '' THEN ? END
		WHERE status = 'waiting' AND expires_at <= ? RETURNING message_id`, t, t, t)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// Cancel takes back a waiting ask of one channel (section 12).
func (s *Store) Cancel(ctx context.Context, id, channelID int64) (bool, error) {
	t := now()
	res, err := s.db.ExecContext(ctx, `UPDATE asks SET status = 'cancelled', answered_at = ?,
		callback_due_at = CASE WHEN callback_url <> '' THEN ? END
		WHERE message_id = ? AND status = 'waiting'
		  AND message_id IN (SELECT id FROM messages WHERE channel_id = ?)`, t, t, id, channelID)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

// Forget deletes messages older than keep whose ask, if any, is closed and has no callback still due.
func (s *Store) Forget(ctx context.Context, keep time.Duration) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM messages WHERE created_at < ? AND id NOT IN
		(SELECT message_id FROM asks WHERE status = 'waiting' OR callback_due_at IS NOT NULL)`, now()-keep.Milliseconds())
	return err
}

// dueCallback is one callback to make.
type dueCallback struct {
	MessageID int64
	Attempts  int
	URL       string
}

// ClaimCallbacks takes up to n callbacks that are due and leases each for lease, so that a slow attempt is not
// made twice.
func (s *Store) ClaimCallbacks(ctx context.Context, n int, lease time.Duration) ([]dueCallback, error) {
	t := now()
	rows, err := s.db.QueryContext(ctx, `UPDATE asks SET callback_due_at = ? WHERE message_id IN
		(SELECT message_id FROM asks WHERE callback_due_at IS NOT NULL AND callback_due_at <= ? ORDER BY callback_due_at LIMIT ?)
		RETURNING message_id, callback_attempts, callback_url`, t+lease.Milliseconds(), t, n)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []dueCallback
	for rows.Next() {
		var d dueCallback
		if err := rows.Scan(&d.MessageID, &d.Attempts, &d.URL); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// CallbackDone records an attempt: next is when the next one is due, nil when there is none (it succeeded, or
// the server gave up).
func (s *Store) CallbackDone(ctx context.Context, id int64, attempts int, next *time.Time, failure string) error {
	var due any
	if next != nil {
		due = next.UnixMilli()
	}
	_, err := s.db.ExecContext(ctx, `UPDATE asks SET callback_attempts = ?, callback_due_at = ?, callback_error = ? WHERE message_id = ?`,
		attempts, due, failure, id)
	return err
}
