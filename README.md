# radio_site

An internet radio directory in Go. Visitors tune in from the browser; members add
stations and see how many people listen.

## Run it

Needs Go 1.27 or newer.

```bash
go run .
```

Open http://localhost:8000. Data goes into `data/radio.db` (SQLite).

## Settings

| Variable | Default | Purpose |
| --- | --- | --- |
| `PORT` | `8000` | Port to listen on |
| `SITE_NAME` | `My Radio Site` | Name in the header and page titles |
| `DATABASE_URL` | none | Postgres address; replaces SQLite when set |
| `ALLOW_PRIVATE_STREAMS` | off | Set to `1` to allow streams on your own computer or network, for testing. Never on a public site |
| `DB_PATH` | `data/radio.db` | Where the SQLite file lives |

## Make someone an admin

Admins can edit or delete any station and delete users at `/admin`. Sign up on the
site first, then:

```bash
go run . make-admin USERNAME
```

## Import the old Django site

This copies users and stations from the version of the site that came before the Go
rewrite. Old passwords keep working. Stations that had no owner go to the user you
name last. It stops without changing anything if a username is already taken.

Put the old `db.sqlite3` and `stations/` folder in `../old_site`, outside the project, then:

```bash
go run . import-django ../old_site/db.sqlite3 ../old_site USERNAME
```

To fill the Heroku database, run it on your computer with Heroku's address:

```bash
DATABASE_URL="$(heroku config:get DATABASE_URL)" go run . import-django ../old_site/db.sqlite3 ../old_site USERNAME
```

## Test

```bash
go test ./...
```

Set `TEST_DATABASE_URL` to run the same tests on Postgres. They erase that database.

## Deploy to Heroku

The app needs the Go buildpack and a Postgres database. It won't start on Heroku
without one, because Heroku's disk is erased on every restart.

```bash
heroku buildpacks:set heroku/go
heroku addons:create heroku-postgresql
heroku run bin/radio_site make-admin USERNAME
```

## How it fits together

- `main.go`: settings, startup and the commands
- `app.go`: routes, accounts, stations, dashboard and admin
- `password.go`, `import.go`: password checks and the import from Django
- `stream.go`: checks whether streams work
- `store.go`: every database query, for SQLite and Postgres
- `templates/`, `static/`: pages, styles and the player, built into the binary

`static/app.js` swaps the page's contents instead of reloading, so the player keeps
going while people browse. Everything but listening also works without JavaScript.

While a stream plays, the browser pings the server every 25 seconds. That drives
the listener counts, and each new listening session counts as one play.

The server opens every station's stream every 5 minutes. After two failures in a row
the station shows as off air.

The typeface is Jost, under the licence in `static/jost-LICENSE.txt`.
