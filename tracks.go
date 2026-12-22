package main

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"time"
)

// Track is a piece of music for Auto DJ. Its sound is stored in pieces, so that
// playing it never needs the whole file in memory.
type Track struct {
	ID, StationID int64
	Position      int64
	Title         string
	Size          int64
	Duration      time.Duration
}

const trackPieceSize = 256 << 10

const trackSchema = `
CREATE TABLE IF NOT EXISTS tracks (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	station_id BIGINT NOT NULL REFERENCES stations(id) ON DELETE CASCADE,
	position BIGINT NOT NULL,
	title TEXT NOT NULL,
	size BIGINT NOT NULL,
	duration_ms BIGINT NOT NULL
);
CREATE INDEX IF NOT EXISTS tracks_station ON tracks (station_id, position);
CREATE TABLE IF NOT EXISTS track_pieces (
	track_id BIGINT NOT NULL REFERENCES tracks(id) ON DELETE CASCADE,
	seq BIGINT NOT NULL,
	data BLOB NOT NULL,
	PRIMARY KEY (track_id, seq)
);`

var errFull = errors.New("no room for more music")

func (s *Store) tracks(ctx context.Context, stationID int64) ([]*Track, error) {
	rows, err := s.db.QueryContext(ctx, s.q(`SELECT id, station_id, position, title, size, duration_ms FROM tracks
		WHERE station_id = ? ORDER BY position, id`), stationID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Track
	for rows.Next() {
		var t Track
		var ms int64
		if err := rows.Scan(&t.ID, &t.StationID, &t.Position, &t.Title, &t.Size, &ms); err != nil {
			return nil, err
		}
		t.Duration = time.Duration(ms) * time.Millisecond
		out = append(out, &t)
	}
	return out, rows.Err()
}

// addTrack stores a track at the end of the list, unless the station's music
// would then exceed limit bytes.
func (s *Store) addTrack(ctx context.Context, t *Track, sound io.Reader, limit int64) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Touching the station first makes uploads to it wait for each other, so
	// that two at once can't both take the last of the room.
	if _, err := tx.ExecContext(ctx, s.q(`UPDATE stations SET hosted = hosted WHERE id = ?`), t.StationID); err != nil {
		return err
	}
	var used, last int64
	if err := tx.QueryRowContext(ctx, s.q(`SELECT CAST(COALESCE(SUM(size), 0) AS BIGINT), COALESCE(MAX(position), 0)
		FROM tracks WHERE station_id = ?`), t.StationID).Scan(&used, &last); err != nil {
		return err
	}
	if used+t.Size > limit {
		return errFull
	}
	if err := tx.QueryRowContext(ctx, s.q(`INSERT INTO tracks (station_id, position, title, size, duration_ms)
		VALUES (?, ?, ?, ?, ?) RETURNING id`), t.StationID, last+1, t.Title, t.Size, t.Duration.Milliseconds()).Scan(&t.ID); err != nil {
		return err
	}
	piece := make([]byte, trackPieceSize)
	for seq := 0; ; seq++ {
		n, err := io.ReadFull(sound, piece)
		if n > 0 {
			if _, err := tx.ExecContext(ctx, s.q(`INSERT INTO track_pieces (track_id, seq, data) VALUES (?, ?, ?)`),
				t.ID, seq, piece[:n]); err != nil {
				return err
			}
		}
		if err == io.EOF || err == io.ErrUnexpectedEOF {
			return tx.Commit()
		}
		if err != nil {
			return err
		}
	}
}

func (s *Store) trackPiece(ctx context.Context, trackID int64, seq int) ([]byte, error) {
	var data []byte
	err := s.db.QueryRowContext(ctx, s.q(`SELECT data FROM track_pieces WHERE track_id = ? AND seq = ?`), trackID, seq).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errNotFound
	}
	return data, err
}

func (s *Store) deleteTrack(ctx context.Context, stationID, trackID int64) error {
	_, err := s.exec(ctx, `DELETE FROM tracks WHERE id = ? AND station_id = ?`, trackID, stationID)
	return err
}

// moveTrackUp swaps a track with the one before it.
func (s *Store) moveTrackUp(ctx context.Context, stationID, trackID int64) error {
	tracks, err := s.tracks(ctx, stationID)
	if err != nil {
		return err
	}
	for i, t := range tracks {
		if t.ID == trackID && i > 0 {
			_, err := s.exec(ctx, `UPDATE tracks SET position = CASE WHEN id = ?
				THEN CAST(? AS BIGINT) ELSE CAST(? AS BIGINT) END WHERE id IN (?, ?)`,
				trackID, tracks[i-1].Position, t.Position, trackID, tracks[i-1].ID)
			return err
		}
	}
	return nil
}

func (s *Store) setStreamKey(ctx context.Context, stationID int64, key string) error {
	_, err := s.exec(ctx, `UPDATE stations SET stream_key = ? WHERE id = ?`, key, stationID)
	return err
}

func (s *Store) setShuffle(ctx context.Context, stationID int64, shuffle bool) error {
	n := 0
	if shuffle {
		n = 1
	}
	_, err := s.exec(ctx, `UPDATE stations SET shuffle = ? WHERE id = ?`, n, stationID)
	return err
}
