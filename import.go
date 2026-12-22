package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
)

// importDjango copies users and stations from the site's previous, Django
// version. Everything is copied or nothing is. Stations without an owner go to
// defaultOwner, one of the imported users. It returns a report for the terminal.
//
// The old "radio_station" table is left out: visitors never saw it.
func (s *Store) importDjango(ctx context.Context, dbPath, mediaDir, defaultOwner string) ([]string, error) {
	old, err := sql.Open("sqlite", "file:"+dbPath+"?mode=ro")
	if err != nil {
		return nil, err
	}
	defer old.Close()
	media, err := os.OpenRoot(mediaDir)
	if err != nil {
		return nil, err
	}
	defer media.Close()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	users := map[int64]int64{} // old ID to new ID
	var owner int64
	rows, err := old.QueryContext(ctx, `SELECT id, username, password, is_active, is_superuser,
		CAST(strftime('%s', date_joined) AS INTEGER) FROM auth_user ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var oldID, id, admin, joined int64
		var name, hash string
		var active, superuser bool
		if err := rows.Scan(&oldID, &name, &hash, &active, &superuser, &joined); err != nil {
			return nil, err
		}
		if !active {
			hash = "" // never matches, so the account stays locked
		}
		if superuser {
			admin = 1
		}
		err := tx.QueryRowContext(ctx, s.q(`INSERT INTO users (username, password_hash, is_admin, created_at)
			VALUES (?, ?, ?, ?) ON CONFLICT DO NOTHING RETURNING id`), name, hash, admin, joined).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("the new site already has a user called %q, so nothing was imported", name)
		}
		if err != nil {
			return nil, err
		}
		users[oldID] = id
		if strings.EqualFold(name, defaultOwner) {
			owner = id
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if owner == 0 {
		return nil, fmt.Errorf("the old site has no user called %q", defaultOwner)
	}

	var report []string
	stations := 0
	rows, err = old.QueryContext(ctx, `SELECT name, description, stream_url, COALESCE(category, ''), COALESCE(image, ''),
		COALESCE(owner_id, 0), CAST(strftime('%s', created_at) AS INTEGER) FROM radio_radiostation ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var name, description, stream, category, image string
		var ownerID, created, id int64
		if err := rows.Scan(&name, &description, &stream, &category, &image, &ownerID, &created); err != nil {
			return nil, err
		}
		newOwner, ok := users[ownerID]
		if !ok {
			newOwner = owner
		}
		var img *Image
		if image != "" {
			if img, err = readImage(media, image); err != nil {
				report = append(report, fmt.Sprintf("%s: imported without its image (%v)", name, err))
			}
		}
		version := int64(0)
		if img != nil {
			version = s.now().UnixMilli()
		}
		if err := tx.QueryRowContext(ctx, s.q(`INSERT INTO stations
			(owner_id, name, description, stream_url, category, image_version, created_at)
			VALUES (?, ?, ?, ?, ?, ?, ?) RETURNING id`),
			newOwner, name, description, stream, category, version, created).Scan(&id); err != nil {
			return nil, err
		}
		if img != nil {
			if _, err := tx.ExecContext(ctx, s.q(`INSERT INTO station_images (station_id, content_type, data) VALUES (?, ?, ?)`),
				id, img.ContentType, img.Data); err != nil {
				return nil, err
			}
		}
		stations++
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	report = append(report, fmt.Sprintf("Imported %d users and %d stations.", len(users), stations))
	return report, tx.Commit()
}

func readImage(dir *os.Root, name string) (*Image, error) {
	f, err := dir.Open(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(f)
	if err != nil {
		return nil, err
	}
	img := &Image{ContentType: http.DetectContentType(data), Data: data}
	if !imageTypes[img.ContentType] {
		return nil, fmt.Errorf("%s isn't a JPEG, PNG, GIF or WebP", name)
	}
	return img, nil
}
