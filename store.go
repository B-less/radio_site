package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"
	_ "modernc.org/sqlite"
)

const (
	// A listener counts as present until this long after their last ping.
	// static/app.js pings every 25 seconds.
	listenerWindow = 90 * time.Second
	sessionLength  = 14 * 24 * time.Hour
	statsDays      = 30
)

var (
	errNotFound  = errors.New("not found")
	errNameTaken = errors.New("username taken")
)

// Written for SQLite; openStore adjusts the few types Postgres names differently.
// Times are Unix seconds and days are UTC dates (YYYY-MM-DD).
const schema = `
CREATE TABLE IF NOT EXISTS users (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	username TEXT NOT NULL,
	password_hash TEXT NOT NULL,
	is_admin BIGINT NOT NULL DEFAULT 0,
	created_at BIGINT NOT NULL
);
CREATE UNIQUE INDEX IF NOT EXISTS users_username ON users (LOWER(username));
CREATE TABLE IF NOT EXISTS sessions (
	token_hash TEXT PRIMARY KEY,
	user_id BIGINT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	expires_at BIGINT NOT NULL
);
CREATE TABLE IF NOT EXISTS stations (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	owner_id BIGINT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
	name TEXT NOT NULL,
	description TEXT NOT NULL,
	stream_url TEXT NOT NULL,
	category TEXT NOT NULL,
	image_version BIGINT NOT NULL DEFAULT 0,
	created_at BIGINT NOT NULL
);
CREATE INDEX IF NOT EXISTS stations_owner ON stations (owner_id);
CREATE TABLE IF NOT EXISTS station_images (
	station_id BIGINT PRIMARY KEY REFERENCES stations(id) ON DELETE CASCADE,
	content_type TEXT NOT NULL,
	data BLOB NOT NULL
);
CREATE TABLE IF NOT EXISTS listeners (
	station_id BIGINT NOT NULL REFERENCES stations(id) ON DELETE CASCADE,
	listener TEXT NOT NULL,
	last_seen BIGINT NOT NULL,
	PRIMARY KEY (station_id, listener)
);
CREATE TABLE IF NOT EXISTS plays (
	station_id BIGINT NOT NULL REFERENCES stations(id) ON DELETE CASCADE,
	day TEXT NOT NULL,
	count BIGINT NOT NULL,
	PRIMARY KEY (station_id, day)
);`

// Columns added to stations since the first release. openStore adds any that an
// existing database lacks.
var stationColumns = []struct{ name, kind string }{
	{"location", "TEXT NOT NULL DEFAULT ''"},
	{"language", "TEXT NOT NULL DEFAULT ''"},
	{"website", "TEXT NOT NULL DEFAULT ''"},
	{"failures", "BIGINT NOT NULL DEFAULT 0"},   // failed stream checks in a row
	{"down_since", "BIGINT NOT NULL DEFAULT 0"}, // when the first of them happened
	{"checked_at", "BIGINT NOT NULL DEFAULT 0"},
	{"hosted", "BIGINT NOT NULL DEFAULT 0"}, // 1 when this server does the broadcasting
	{"stream_key", "TEXT NOT NULL DEFAULT ''"},
	{"shuffle", "BIGINT NOT NULL DEFAULT 0"},
}

type User struct {
	ID           int64
	Username     string
	PasswordHash string
	IsAdmin      bool
	Created      time.Time
}

type Station struct {
	ID           int64
	OwnerID      int64
	Owner        string
	Name         string
	Description  string
	StreamURL    string // empty when hosted
	Category     string
	Location     string
	Language     string
	Website      string
	ImageVersion int64 // 0 means no image
	Created      time.Time
	Listeners    int64
	Plays        int64 // over the last statsDays days
	Failures     int64
	DownSince    time.Time
	Checked      bool

	// For stations that this server broadcasts itself
	Hosted     bool
	StreamKey  string // the password for broadcasting apps
	Shuffle    bool
	TrackCount int64
	Live       bool
}

// PlayURL is where the player gets the sound.
func (s *Station) PlayURL() string {
	if s.Hosted {
		return fmt.Sprintf("/listen/%d", s.ID)
	}
	return s.StreamURL
}

func (s *Station) OffAir() bool {
	if s.Hosted {
		return !s.Live && s.TrackCount == 0
	}
	return s.Failures >= offAirAfter
}

// StreamStatus describes the state of the stream in a few words.
func (s *Station) StreamStatus() string {
	switch {
	case s.OffAir():
		return "Off air"
	case s.Live:
		return "Live"
	case s.Hosted:
		return "Auto DJ"
	case !s.Checked:
		return "Not checked yet"
	case s.Failures > 0:
		return "Not answering"
	}
	return "On air"
}

type Image struct {
	ContentType string
	Data        []byte
}

type Store struct {
	db       *sql.DB
	postgres bool
	now      func() time.Time
	isLive   func(stationID int64) bool // whether a show is on, for hosted stations
}

// openStore uses Postgres when dbURL is set, otherwise a SQLite file at path.
func openStore(dbURL, path string) (*Store, error) {
	s := &Store{postgres: dbURL != "", now: time.Now, isLive: func(int64) bool { return false }}
	ddl := schema + trackSchema
	var err error
	if s.postgres {
		ddl = strings.NewReplacer(
			"INTEGER PRIMARY KEY AUTOINCREMENT", "BIGSERIAL PRIMARY KEY",
			"BLOB", "BYTEA").Replace(ddl)
		if s.db, err = sql.Open("pgx", dbURL); err != nil {
			return nil, err
		}
		s.db.SetMaxOpenConns(10) // Heroku's small plans allow 20
	} else {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return nil, err
		}
		if s.db, err = sql.Open("sqlite", path+"?_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)"); err != nil {
			return nil, err
		}
		s.db.SetMaxOpenConns(1) // SQLite has a single writer
	}
	if _, err := s.db.Exec(ddl); err != nil {
		s.db.Close()
		return nil, err
	}
	for _, c := range stationColumns {
		if rows, err := s.db.Query("SELECT " + c.name + " FROM stations LIMIT 0"); err == nil {
			rows.Close()
			continue
		}
		if _, err := s.db.Exec("ALTER TABLE stations ADD COLUMN " + c.name + " " + c.kind); err != nil {
			s.db.Close()
			return nil, err
		}
	}
	return s, nil
}

// q turns ? placeholders into $1, $2… for Postgres.
func (s *Store) q(query string) string {
	if !s.postgres {
		return query
	}
	var b strings.Builder
	n := 0
	for _, r := range query {
		if r == '?' {
			n++
			b.WriteString("$" + strconv.Itoa(n))
		} else {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func (s *Store) exec(ctx context.Context, query string, args ...any) (int64, error) {
	res, err := s.db.ExecContext(ctx, s.q(query), args...)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// Users and sessions

func (s *Store) createUser(ctx context.Context, username, hash string) (int64, error) {
	var id int64
	err := s.db.QueryRowContext(ctx, s.q(`INSERT INTO users (username, password_hash, created_at)
		VALUES (?, ?, ?) ON CONFLICT DO NOTHING RETURNING id`), username, hash, s.now().Unix()).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, errNameTaken
	}
	return id, err
}

const userColumns = `SELECT u.id, u.username, u.password_hash, u.is_admin, u.created_at FROM users u `

func scanUser(scan func(...any) error) (*User, error) {
	var u User
	var created int64
	err := scan(&u.ID, &u.Username, &u.PasswordHash, &u.IsAdmin, &created)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errNotFound
	}
	u.Created = time.Unix(created, 0).UTC()
	return &u, err
}

func (s *Store) userByName(ctx context.Context, username string) (*User, error) {
	return scanUser(s.db.QueryRowContext(ctx, s.q(userColumns+`WHERE LOWER(u.username) = LOWER(?)`), username).Scan)
}

func (s *Store) userBySession(ctx context.Context, tokenHash string) (*User, error) {
	return scanUser(s.db.QueryRowContext(ctx, s.q(userColumns+`JOIN sessions s ON s.user_id = u.id
		WHERE s.token_hash = ? AND s.expires_at > ?`), tokenHash, s.now().Unix()).Scan)
}

func (s *Store) users(ctx context.Context) ([]*User, error) {
	rows, err := s.db.QueryContext(ctx, userColumns+`ORDER BY u.id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*User
	for rows.Next() {
		u, err := scanUser(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

func (s *Store) makeAdmin(ctx context.Context, username string) error {
	n, err := s.exec(ctx, `UPDATE users SET is_admin = 1 WHERE LOWER(username) = LOWER(?)`, username)
	if err == nil && n == 0 {
		return errNotFound
	}
	return err
}

func (s *Store) setHash(ctx context.Context, userID int64, hash string) error {
	_, err := s.exec(ctx, `UPDATE users SET password_hash = ? WHERE id = ?`, hash, userID)
	return err
}

// setPassword also signs the user out everywhere.
func (s *Store) setPassword(ctx context.Context, userID int64, hash string) error {
	if err := s.setHash(ctx, userID, hash); err != nil {
		return err
	}
	_, err := s.exec(ctx, `DELETE FROM sessions WHERE user_id = ?`, userID)
	return err
}

func (s *Store) deleteUser(ctx context.Context, id int64) error {
	_, err := s.exec(ctx, `DELETE FROM users WHERE id = ?`, id)
	return err
}

func (s *Store) createSession(ctx context.Context, tokenHash string, userID int64) error {
	now := s.now()
	if _, err := s.exec(ctx, `DELETE FROM sessions WHERE expires_at <= ?`, now.Unix()); err != nil {
		return err
	}
	_, err := s.exec(ctx, `INSERT INTO sessions (token_hash, user_id, expires_at) VALUES (?, ?, ?)`,
		tokenHash, userID, now.Add(sessionLength).Unix())
	return err
}

func (s *Store) deleteSession(ctx context.Context, tokenHash string) error {
	_, err := s.exec(ctx, `DELETE FROM sessions WHERE token_hash = ?`, tokenHash)
	return err
}

// Stations

// stations returns stations matching where, newest first and those off air last. A limit of 0 means all.
func (s *Store) stations(ctx context.Context, limit int, where string, args ...any) ([]*Station, error) {
	query := `SELECT s.id, s.owner_id, u.username, s.name, s.description, s.stream_url, s.category,
		s.location, s.language, s.website, s.image_version, s.created_at, s.failures, s.down_since, s.checked_at,
		s.hosted, s.stream_key, s.shuffle, (SELECT COUNT(*) FROM tracks t WHERE t.station_id = s.id),
		(SELECT COUNT(*) FROM listeners l WHERE l.station_id = s.id AND l.last_seen > ?),
		(SELECT CAST(COALESCE(SUM(p.count), 0) AS BIGINT) FROM plays p WHERE p.station_id = s.id AND p.day >= ?)
		FROM stations s JOIN users u ON u.id = s.owner_id `
	if where != "" {
		query += "WHERE " + where
	}
	query += " ORDER BY CASE WHEN s.hosted = 0 AND s.failures >= " + strconv.Itoa(offAirAfter) + " THEN 1 ELSE 0 END, s.id DESC"
	if limit > 0 {
		query += " LIMIT " + strconv.Itoa(limit)
	}
	now := s.now()
	args = append([]any{now.Add(-listenerWindow).Unix(), day(now, statsDays-1)}, args...)
	rows, err := s.db.QueryContext(ctx, s.q(query), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Station
	for rows.Next() {
		var st Station
		var created, down, checked int64
		if err := rows.Scan(&st.ID, &st.OwnerID, &st.Owner, &st.Name, &st.Description, &st.StreamURL,
			&st.Category, &st.Location, &st.Language, &st.Website, &st.ImageVersion, &created,
			&st.Failures, &down, &checked, &st.Hosted, &st.StreamKey, &st.Shuffle, &st.TrackCount, &st.Listeners, &st.Plays); err != nil {
			return nil, err
		}
		st.Created = time.Unix(created, 0).UTC()
		st.DownSince = time.Unix(down, 0).UTC()
		st.Checked = checked > 0
		st.Live = st.Hosted && s.isLive(st.ID)
		out = append(out, &st)
	}
	return out, rows.Err()
}

func (s *Store) station(ctx context.Context, id int64) (*Station, error) {
	list, err := s.stations(ctx, 1, "s.id = ?", id)
	if err != nil {
		return nil, err
	}
	if len(list) == 0 {
		return nil, errNotFound
	}
	return list[0], nil
}

// saveStation inserts st when it has no ID and updates it otherwise.
// A nil image leaves the current one in place.
func (s *Store) saveStation(ctx context.Context, st *Station, img *Image) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := s.now()
	hosted := 0
	if st.Hosted {
		hosted = 1
	}
	if st.ID == 0 {
		err = tx.QueryRowContext(ctx, s.q(`INSERT INTO stations (owner_id, name, description, stream_url, category,
			location, language, website, hosted, stream_key, created_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?) RETURNING id`),
			st.OwnerID, st.Name, st.Description, st.StreamURL, st.Category, st.Location, st.Language, st.Website,
			hosted, st.StreamKey, now.Unix()).Scan(&st.ID)
	} else {
		// A new stream address starts with a clean record.
		_, err = tx.ExecContext(ctx, s.q(`UPDATE stations SET name = ?, description = ?, category = ?,
			location = ?, language = ?, website = ?, hosted = ?, stream_key = ?,
			failures = CASE WHEN stream_url = ? THEN failures ELSE 0 END,
			checked_at = CASE WHEN stream_url = ? THEN checked_at ELSE 0 END,
			stream_url = ? WHERE id = ?`),
			st.Name, st.Description, st.Category, st.Location, st.Language, st.Website, hosted, st.StreamKey,
			st.StreamURL, st.StreamURL, st.StreamURL, st.ID)
	}
	if err != nil {
		return err
	}
	if img != nil {
		if _, err := tx.ExecContext(ctx, s.q(`INSERT INTO station_images (station_id, content_type, data) VALUES (?, ?, ?)
			ON CONFLICT (station_id) DO UPDATE SET content_type = excluded.content_type, data = excluded.data`),
			st.ID, img.ContentType, img.Data); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, s.q(`UPDATE stations SET image_version = ? WHERE id = ?`),
			now.UnixMilli(), st.ID); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// recordCheck stores the outcome of checking a station's stream, unless the
// address has changed since the check began.
func (s *Store) recordCheck(ctx context.Context, id int64, streamURL string, ok bool) error {
	now := s.now().Unix()
	if ok {
		_, err := s.exec(ctx, `UPDATE stations SET failures = 0, checked_at = ? WHERE id = ? AND stream_url = ?`, now, id, streamURL)
		return err
	}
	_, err := s.exec(ctx, `UPDATE stations SET down_since = CASE WHEN failures = 0 THEN ? ELSE down_since END,
		failures = failures + 1, checked_at = ? WHERE id = ? AND stream_url = ?`, now, now, id, streamURL)
	return err
}

func (s *Store) deleteStation(ctx context.Context, id int64) error {
	_, err := s.exec(ctx, `DELETE FROM stations WHERE id = ?`, id)
	return err
}

func (s *Store) image(ctx context.Context, stationID int64) (*Image, error) {
	var img Image
	err := s.db.QueryRowContext(ctx, s.q(`SELECT content_type, data FROM station_images WHERE station_id = ?`), stationID).
		Scan(&img.ContentType, &img.Data)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errNotFound
	}
	return &img, err
}

// Listening

// ping records that a listener is still tuned in, and counts a play if they
// weren't already.
func (s *Store) ping(ctx context.Context, stationID int64, listener string) error {
	now := s.now()
	if _, err := s.exec(ctx, `DELETE FROM listeners WHERE last_seen <= ?`, now.Add(-listenerWindow).Unix()); err != nil {
		return err
	}
	n, err := s.exec(ctx, `UPDATE listeners SET last_seen = ? WHERE station_id = ? AND listener = ?`, now.Unix(), stationID, listener)
	if err != nil || n > 0 {
		return err
	}
	n, err = s.exec(ctx, `INSERT INTO listeners (station_id, listener, last_seen) VALUES (?, ?, ?) ON CONFLICT DO NOTHING`,
		stationID, listener, now.Unix())
	if err != nil || n == 0 {
		return err
	}
	_, err = s.exec(ctx, `INSERT INTO plays (station_id, day, count) VALUES (?, ?, 1)
		ON CONFLICT (station_id, day) DO UPDATE SET count = plays.count + 1`, stationID, day(now, 0))
	return err
}

// dailyPlays returns, per station of the owner, plays for each of the last
// statsDays days, oldest first.
func (s *Store) dailyPlays(ctx context.Context, ownerID int64) (map[int64][]int64, error) {
	now := s.now()
	index := map[string]int{}
	for i := range statsDays {
		index[day(now, statsDays-1-i)] = i
	}
	rows, err := s.db.QueryContext(ctx, s.q(`SELECT p.station_id, p.day, p.count FROM plays p
		JOIN stations s ON s.id = p.station_id WHERE s.owner_id = ? AND p.day >= ?`), ownerID, day(now, statsDays-1))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64][]int64{}
	for rows.Next() {
		var id, count int64
		var d string
		if err := rows.Scan(&id, &d, &count); err != nil {
			return nil, err
		}
		if out[id] == nil {
			out[id] = make([]int64, statsDays)
		}
		if i, ok := index[d]; ok {
			out[id][i] = count
		}
	}
	return out, rows.Err()
}

func day(t time.Time, ago int) string {
	return t.UTC().AddDate(0, 0, -ago).Format(time.DateOnly)
}
