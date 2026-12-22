# radio_site

An internet radio site in Go. Visitors tune in from the browser. Members broadcast
from the site, live or with Auto DJ, or link a stream they run elsewhere, and see how
many people listen.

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
| `LIVE_PORT` | `8005` | Port for broadcasting apps, or `off`. Always off on Heroku |
| `LIVE_HOST` | the site's own address | Address shown to broadcasters, if it differs from the site's |
| `MUSIC_MB` | `200` | Room for Auto DJ music, per station |
| `DB_PATH` | `data/radio.db` | Where the SQLite file lives |

## Broadcast

Add a station and choose "This site". Its Broadcast page has two halves:

- **Auto DJ** plays the MP3 files you upload, in order or shuffled, whenever nobody
  is live. It only runs while someone listens.
- **Go live** shows the details to enter in BUTT, Mixxx or any other app that sends
  MP3 to an Icecast 2 server. A live show takes over from Auto DJ and hands back
  when it ends.

Other players can use `/listen/STATION_ID`.

For a stream that runs elsewhere, such as Radio.co, choose "Another service" and enter
its address. For Radio.co the station ID is enough.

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

Auto DJ works on Heroku, but live shows don't: broadcasting apps can't connect,
because Heroku only passes web traffic through. Music is stored in Postgres, so check
it against your plan's size limit. Run one web dyno only: each would play its own stream.

## Deploy to your own server

Live shows need a server where you can open a port. Build with `go build`, run the
program as a service, and:

- put a web server with HTTPS, such as Caddy or nginx, in front of `PORT`. For music
  uploads, let it accept requests of 250 MB
- open `LIVE_PORT` in the firewall. Broadcasting apps connect to it directly
- if a proxy such as Cloudflare hides the server, set `LIVE_HOST` to an address that
  reaches it
- back up `data/`, which holds everything, music included

Broadcasting apps send their password unencrypted, as is usual for Icecast. It only
works for that one station, and the Broadcast page can replace it.

Each listener uses as much bandwidth as the stream: 100 people at 128 kbit/s need
about 13 Mbit/s.

## How it fits together

- `main.go`: settings, startup and the commands
- `app.go`: routes, accounts, stations, dashboard and admin
- `password.go`, `import.go`: password checks and the import from Django
- `stream.go`: checks whether streams work
- `broadcast.go`: the Broadcast page, uploads and the listening address
- `hub.go`: mixes live shows and Auto DJ into one stream per station
- `ingest.go`: takes in live shows from broadcasting apps
- `mp3.go`, `tracks.go`: reading and storing music
- `store.go`: every database query, for SQLite and Postgres
- `templates/`, `static/`: pages, styles and the player, built into the binary

`static/app.js` swaps the page's contents instead of reloading, so the player keeps
going while people browse. Everything but listening also works without JavaScript.

While a stream plays, the browser pings the server every 10 seconds. That drives
the listener counts, and each new listening session counts as one play.

The server opens every linked stream every 5 minutes. After two failures in a row
the station shows as off air.

The typeface is Jost, under the licence in `static/jost-LICENSE.txt`.
